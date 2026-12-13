package compute

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cftypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

type validationFailure struct {
	code    AuthorizationError
	message string
	step    *SetupStep
}

func setupFailure(step SetupStep, code AuthorizationError, format string, args ...any) *validationFailure {
	f := fail(code, format, args...)
	f.step = &step
	return f
}

func (f *validationFailure) Error() string { return f.message }

func fail(code AuthorizationError, format string, args ...any) *validationFailure {
	return &validationFailure{code: code, message: database.Truncate(fmt.Sprintf(format, args...), maxMessage)}
}

const maxMessage = 512

type validated struct {
	stackID         string
	nodeRoleARN     string
	instanceProfile string
}

// Validate checks the pending authorization, or the active one without a
// pending one, now. A failed check is not an error: the authorization
// carries its code and message.
func (c *Compute) Validate(ctx context.Context, account identity.UserID) (Connection, error) {
	row, err := c.queries.ConnectionOfAccount(ctx, uuid.UUID(account))
	if errors.Is(err, pgx.ErrNoRows) {
		return Connection{}, connectionNotFound()
	}
	if err != nil {
		return Connection{}, fmt.Errorf("read connection: %w", err)
	}
	if err := c.validateConnection(ctx, row.ID, true); err != nil {
		return Connection{}, err
	}
	return c.connectionByID(ctx, row.ID)
}

func (c *Compute) validateConnection(ctx context.Context, id uuid.UUID, manual bool) error {
	var target Authorization
	var conn Connection
	var revision int32
	err := pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		q := c.queries.WithTx(tx)
		row, locked, err := lockedConnection(ctx, q, q.LockConnection, id)
		if err != nil {
			return err
		}
		conn = locked
		switch conn.Phase {
		case ConnDraining, ConnRevoking, ConnVerifying, ConnActionRequire, ConnRetiring:
			return &apitypes.Error{Code: apitypes.Conflict, Message: "AWS account connection is being removed"}
		case ConnValidating:
			if manual {
				return &apitypes.Error{Code: apitypes.Conflict, Message: "AWS account connection validation is already running"}
			}
		case ConnAwaiting, ConnReady, ConnDegraded, ConnReconnecting:
		}
		switch {
		case conn.Pending != nil:
			target = *conn.Pending
		case conn.Active != nil:
			target = *conn.Active
		default:
			return &apitypes.Error{Code: apitypes.Conflict, Message: "AWS account connection has no authorization to validate"}
		}
		if err := q.StartValidation(ctx, target.ID); err != nil {
			return fmt.Errorf("start validation: %w", err)
		}
		phase := ConnValidating
		if conn.Pending != nil && conn.Active != nil {
			phase = ConnReconnecting
		}
		updated, err := q.SetConnectionPhase(ctx, SetConnectionPhaseParams{
			ID: id, Phase: string(phase), StepAttempts: row.StepAttempts,
			StepDelaySeconds: new((5 * time.Minute).Seconds()),
		})
		if err != nil {
			return fmt.Errorf("set connection phase: %w", err)
		}
		revision = updated.Revision
		return nil
	})
	if err != nil {
		return fmt.Errorf("validate connection: %w", err)
	}

	result, checkErr := c.checkAuthorization(ctx, conn, target)
	var failure *validationFailure
	if checkErr != nil && !errors.As(checkErr, &failure) {
		failure = fail(ErrUpstreamUnavailabl, "%v", checkErr)
	}

	err = pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		q := c.queries.WithTx(tx)
		row, err := q.LockConnection(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("lock connection: %w", err)
		}
		if row.Revision != revision {
			return &apitypes.Error{Code: apitypes.Conflict, Message: "AWS account connection validation was superseded"}
		}
		attempts := row.StepAttempts + 1
		if failure != nil {
			if err := q.AuthorizationFailed(ctx, AuthorizationFailedParams{
				ID: target.ID, ErrorCode: new(string(failure.code)), ErrorMessage: &failure.message, SetupStep: (*string)(failure.step),
			}); err != nil {
				return fmt.Errorf("record failure: %w", err)
			}
			phase := ConnDegraded
			switch {
			case conn.Pending != nil && target.ID == conn.Pending.ID && conn.Active != nil:
				phase = ConnReconnecting
			case conn.Active == nil && (failure.step != nil || failure.code == ErrAssumeRoleDenied || failure.code == ErrUpstreamUnavailabl):
				phase = ConnAwaiting
			}
			return setPhase(ctx, q, id, phase, new(nextCheck(target, failure, attempts)), attempts, nil)
		}
		if err := q.AuthorizationValidated(ctx, AuthorizationValidatedParams{
			ID: target.ID, StackID: pick.NilIfZero(result.stackID),
			NodeRoleArn: pick.NilIfZero(result.nodeRoleARN), NodeInstanceProfile: pick.NilIfZero(result.instanceProfile),
		}); err != nil {
			return fmt.Errorf("record validation: %w", err)
		}
		if conn.Pending == nil || target.ID != conn.Pending.ID {
			return setPhase(ctx, q, id, ConnReady, nil, 0, nil)
		}
		if conn.Active != nil {
			if err := q.SetAuthorizationPhase(ctx, SetAuthorizationPhaseParams{ID: conn.Active.ID, Phase: string(AuthRetiring), Slot: new(string(slotRetiring))}); err != nil {
				return fmt.Errorf("retire active authorization: %w", err)
			}
		}
		if err := q.SetAuthorizationPhase(ctx, SetAuthorizationPhaseParams{ID: target.ID, Phase: string(AuthReady), Slot: new(string(slotActive))}); err != nil {
			return fmt.Errorf("activate authorization: %w", err)
		}
		if conn.Active != nil {
			return setPhase(ctx, q, id, ConnRetiring, dueNow(), 0, nil)
		}
		if err := setPhase(ctx, q, id, ConnReady, nil, 0, nil); err != nil {
			return err
		}
		return notifyChannel(ctx, tx, id)
	})
	if err != nil {
		return fmt.Errorf("record validation: %w", err)
	}
	return nil
}

func (c *Compute) checkAuthorization(ctx context.Context, conn Connection, a Authorization) (validated, error) {
	clients := c.aws()
	session := "lazycloud-validate-" + conn.ID.String()[:8]
	assumed := clients.assume(a.RoleARN, a.externalID, session, conn.ID.String())
	identity, err := clients.sts(assumed, a.Region).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		refused := accessDenied(err) || awsCode(err) == ""
		switch {
		case refused && a.SetupStep != nil:
			return validated{}, roleRefusedDuringSetup(a, err)
		case refused:
			return validated{}, fail(ErrAssumeRoleDenied, "AWS refused AssumeRole on %s with its external ID: %s", a.RoleARN, describeAWSError(err))
		}
		return validated{}, fail(ErrUpstreamUnavailabl, "AWS STS: %s", describeAWSError(err))
	}
	if aws.ToString(identity.Account) != conn.AWSAccountID {
		return validated{}, fail(ErrAccountMismatch, "AWS assumed-role identity does not match the connected account and role")
	}
	for _, wrong := range []string{"", "incorrect-" + a.externalID[:8]} {
		probe := clients.assume(a.RoleARN, wrong, session+"-probe", conn.ID.String())
		if wrong == "" {
			probe = c.assumeWithoutExternalID(a.RoleARN, session+"-probe")
		}
		if _, err := clients.sts(probe, a.Region).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{}); err == nil {
			return validated{}, fail(ErrExternalIDOpen, "AWS authorization role accepted AssumeRole without the exact external ID")
		}
	}
	result := validated{
		instanceProfile: existingRoleNodeProfile,
		nodeRoleARN:     fmt.Sprintf("arn:aws:iam::%s:role/%s", accountOfRole(a.RoleARN), existingRoleNodeProfile),
	}
	if a.Mode == ModeManagedStack {
		if result, err = c.checkStack(ctx, clients, assumed, a); err != nil {
			return validated{}, err
		}
	}
	return result, c.checkFleetAccess(ctx, clients, assumed, a)
}

func (c *Compute) checkFleetAccess(ctx context.Context, clients awsClients, scope awsScope, a Authorization) error {
	_, err := clients.ec2(scope, a.Region).DescribeInstances(ctx, &ec2.DescribeInstancesInput{
		Filters: []ec2types.Filter{c.fleetFilter()}, MaxResults: aws.Int32(5),
	})
	switch {
	case err == nil:
		return nil
	case !accessDenied(err):
		return fail(ErrUpstreamUnavailabl, "AWS EC2: %s", describeAWSError(err))
	case a.SetupStep != nil:
		// IAM applies a new role's policy to EC2 a few seconds after
		// CloudFormation reports the role created.
		return setupFailure(SetupStackCreating, ErrPermissionDrift, "AWS refused DescribeInstances while it applies the role's permissions: %s", describeAWSError(err))
	}
	return fail(ErrPermissionDrift, "AWS refused DescribeInstances: %s", describeAWSError(err))
}

func roleRefusedDuringSetup(a Authorization, err error) *validationFailure {
	stackNotCreatedYet := *a.SetupStep == SetupWaitingForStack
	stackSeenFailing := *a.SetupStep == SetupStackFailed && a.ErrorCode != nil
	switch {
	case stackNotCreatedYet:
		return setupFailure(SetupWaitingForStack, ErrAssumeRoleDenied,
			"AWS refused AssumeRole on %s: stack %s is not created yet: %s", a.RoleARN, a.StackName, describeAWSError(err))
	case stackSeenFailing:
		return setupFailure(SetupStackFailed, *a.ErrorCode, "%s", a.ErrorMessage)
	}
	return rollbackDeletedRole(a)
}

func rollbackDeletedRole(a Authorization) *validationFailure {
	return setupFailure(SetupStackFailed, ErrAssumeRoleDenied,
		"stack %s failed and AWS deleted its role; delete the stack in CloudFormation, then create it again", a.StackName)
}

func (c *Compute) assumeWithoutExternalID(role, session string) awsScope {
	return awsScope{credentials: aws.NewCredentialsCache(stsAssume{client: c.sts, role: role, session: session})}
}

type stsAssume struct {
	client  *sts.Client
	role    string
	session string
}

func (s stsAssume) Retrieve(ctx context.Context) (aws.Credentials, error) {
	out, err := s.client.AssumeRole(ctx, &sts.AssumeRoleInput{RoleArn: aws.String(s.role), RoleSessionName: aws.String(s.session)})
	if err != nil {
		return aws.Credentials{}, fmt.Errorf("assume role: %w", err)
	}
	return aws.Credentials{
		AccessKeyID: aws.ToString(out.Credentials.AccessKeyId), SecretAccessKey: aws.ToString(out.Credentials.SecretAccessKey),
		SessionToken: aws.ToString(out.Credentials.SessionToken), CanExpire: true, Expires: aws.ToTime(out.Credentials.Expiration),
	}, nil
}

func (c *Compute) checkStack(ctx context.Context, clients awsClients, scope awsScope, a Authorization) (validated, error) {
	if !slices.ContainsFunc(stackTemplates(), func(t stackTemplate) bool {
		return t.version == a.TemplateVersion && t.sha256() == a.TemplateSHA256
	}) {
		return validated{}, fail(ErrStackDrift, "AWS managed authorization uses an obsolete connection template; reconnect it")
	}
	out, err := clients.cloudFormation(scope, a.Region).DescribeStacks(ctx, &cloudformation.DescribeStacksInput{StackName: aws.String(a.StackName)})
	if err != nil {
		if accessDenied(err) {
			return validated{}, fail(ErrPermissionDrift, "AWS refused DescribeStacks: %s", describeAWSError(err))
		}
		return validated{}, fail(ErrStackDrift, "authorization stack %s was not found: %s", a.StackName, describeAWSError(err))
	}
	if len(out.Stacks) != 1 {
		return validated{}, fail(ErrStackDrift, "authorization stack %s was not found", a.StackName)
	}
	stack := out.Stacks[0]
	if a.SetupStep != nil && stack.StackStatus == cftypes.StackStatusCreateInProgress {
		return validated{}, setupFailure(SetupStackCreating, ErrStackDrift, "%s", stackProgress(ctx, clients.cloudFormation(scope, a.Region), stack))
	}
	if a.SetupStep != nil && stack.StackStatus != cftypes.StackStatusCreateComplete {
		return validated{}, setupFailure(SetupStackFailed, ErrStackDrift, "stack %s failed (%s): %s", a.StackName, stack.StackStatus,
			stackFailure(ctx, clients.cloudFormation(scope, a.Region), stack))
	}
	if stack.StackStatus != cftypes.StackStatusCreateComplete && stack.StackStatus != cftypes.StackStatusUpdateComplete {
		return validated{}, fail(ErrStackDrift, "authorization stack is not ready (%s)", stack.StackStatus)
	}
	outputs := map[string]string{}
	for _, o := range stack.Outputs {
		outputs[aws.ToString(o.OutputKey)] = aws.ToString(o.OutputValue)
	}
	if outputs["ConnectionRoleArn"] != a.RoleARN {
		return validated{}, fail(ErrStackDrift, "authorization stack outputs another role")
	}
	return validated{
		stackID: aws.ToString(stack.StackId), nodeRoleARN: outputs["NodeRoleArn"], instanceProfile: outputs["NodeInstanceProfileName"],
	}, nil
}

func (c *Compute) advanceConnection(ctx context.Context, id uuid.UUID) error {
	conn, err := c.connectionByID(ctx, id)
	if apitypes.CodeOf(err) == apitypes.NotFound {
		return nil
	}
	if err != nil {
		return err
	}
	switch conn.Phase {
	case ConnAwaiting, ConnReconnecting, ConnDegraded, ConnValidating, ConnReady:
		if p := conn.Pending; p != nil && p.expiresAt != nil && p.expiresAt.Before(time.Now()) {
			return c.settle(ctx, conn, c.expirePending(conn))
		}
		err := c.validateConnection(ctx, id, false)
		if apitypes.CodeOf(err) == apitypes.Conflict {
			return nil
		}
		return err
	case ConnRetiring:
		return c.settle(ctx, conn, c.retire(ctx, conn))
	case ConnDraining:
		return c.settle(ctx, conn, c.drain(ctx, conn))
	case ConnRevoking, ConnVerifying:
		return c.settle(ctx, conn, c.revoke(ctx, conn))
	case ConnActionRequire:
	}
	return nil
}

func accountOfRole(arn string) string {
	if m := roleARNPattern.FindStringSubmatch(arn); m != nil {
		return m[2]
	}
	return ""
}

const setupChecks = 30 * time.Minute

const setupCheck = 2 * time.Second

func nextCheck(a Authorization, failure *validationFailure, attempts int32) time.Duration {
	if failure.step != nil && time.Since(a.CreatedAt) < setupChecks {
		return setupCheck
	}
	return arith.Doubled(time.Second, 300*time.Second, int(attempts-1))
}

func stackProgress(ctx context.Context, cf *cloudformation.Client, stack cftypes.Stack) string {
	creating := "AWS is creating the stack"
	out, err := cf.DescribeStackEvents(ctx, &cloudformation.DescribeStackEventsInput{StackName: stack.StackId})
	if err != nil {
		return creating
	}
	seen := map[string]bool{}
	// Events are newest first.
	for _, e := range out.StackEvents {
		resource := aws.ToString(e.LogicalResourceId)
		if seen[resource] || resource == aws.ToString(stack.StackName) {
			continue
		}
		seen[resource] = true
		if e.ResourceStatus != cftypes.ResourceStatusCreateInProgress {
			continue
		}
		switch resource {
		case "ConnectionRole":
			return "AWS is creating the connection role"
		case "NodeRole":
			return "AWS is creating the node role"
		case "NodeInstanceProfile":
			return "AWS is creating the node instance profile"
		}
		return creating
	}
	return creating
}

func stackFailure(ctx context.Context, cf *cloudformation.Client, stack cftypes.Stack) string {
	reason := cmp.Or(aws.ToString(stack.StackStatusReason), string(stack.StackStatus))
	out, err := cf.DescribeStackEvents(ctx, &cloudformation.DescribeStackEventsInput{StackName: stack.StackId})
	if err != nil {
		return reason
	}
	// Events are newest first; the earliest failure caused the rollback.
	for _, e := range slices.Backward(out.StackEvents) {
		if e.ResourceStatus != cftypes.ResourceStatusCreateFailed {
			continue
		}
		if resource := aws.ToString(e.LogicalResourceId); resource != aws.ToString(stack.StackName) {
			return resource + ": " + aws.ToString(e.ResourceStatusReason)
		}
		return aws.ToString(e.ResourceStatusReason)
	}
	return reason
}
