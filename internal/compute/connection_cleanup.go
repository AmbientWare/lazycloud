package compute

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cftypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

const (
	cleanupAttempts        = 12
	connectionStepDeadline = 110 * time.Second
	settleTimeout          = 10 * time.Second
	connectionStepLease    = connectionStepDeadline + settleTimeout
	connectionStepsPerPass = 50
)

func (c *Compute) aws() awsClients {
	return awsClients{base: c.fleet.AWS, endpoints: c.fleet.Endpoints, platform: c.sts}
}

func inTx(ctx context.Context, c *Compute, fn func(pgx.Tx) error) error {
	if err := pgx.BeginFunc(ctx, c.pool, fn); err != nil {
		return fmt.Errorf("connection step: %w", err)
	}
	return nil
}

func notifyChannel(ctx context.Context, tx pgx.Tx, id uuid.UUID) error {
	return database.Notify(ctx, tx, ChannelCompute, id.String())
}

type customerAction struct {
	label string
	cause error
	url   string
}

func (e *customerAction) Error() string { return e.label + ": " + describeAWSError(e.cause) }
func (e *customerAction) Unwrap() error { return e.cause }

var errRoleGone = errors.New("AWS refused AssumeRole on the connection role")

type outcome struct {
	done   func(ctx context.Context, tx pgx.Tx, q *Queries) error
	err    error
	action *CustomerStep
	until  *time.Time
}

func moveTo(conn Connection, phase ConnectionPhase, next *time.Duration) outcome {
	return outcome{done: func(ctx context.Context, _ pgx.Tx, q *Queries) error {
		return setPhase(ctx, q, conn.ID, phase, next, 0)
	}}
}

func roleRefused(err error, action *CustomerStep) outcome {
	if err == nil {
		err = &customerAction{label: action.Label, cause: errRoleGone}
	}
	return outcome{err: err, action: action}
}

func (c *Compute) settle(ctx context.Context, conn Connection, o outcome) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
	defer cancel()
	var refused *customerAction
	err := inTx(ctx, c, func(tx pgx.Tx) error {
		q := c.queries.WithTx(tx)
		row, err := q.LockConnection(ctx, conn.ID)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && int(row.Revision) != conn.Revision {
			return nil
		}
		if err != nil {
			return fmt.Errorf("lock connection: %w", err)
		}
		attempts := row.StepAttempts
		switch {
		case o.done != nil:
			return o.done(ctx, tx, q)
		case errors.As(o.err, &refused):
			step := *o.action
			step.Label = database.Truncate(refused.label, maxMessage)
			step.URL = cmp.Or(refused.url, step.URL)
			return awaitCustomer(ctx, q, conn, attempts, &step)
		case o.until != nil:
			return setPhase(ctx, q, conn.ID, conn.stage(), new(min(time.Until(*o.until), time.Minute)), attempts)
		case conn.Phase == ConnActionRequire:
			return awaitCustomer(ctx, q, conn, attempts, conn.Customer)
		case attempts >= cleanupAttempts:
			return awaitCustomer(ctx, q, conn, attempts,
				cmp.Or(o.action, &CustomerStep{URL: stacksURL(connectionRegion), Label: "Review LazyCloud's resources in AWS"}))
		}
		return setPhase(ctx, q, conn.ID, conn.Phase, new(cleanupBackoff(attempts)), attempts+1)
	})
	if err == nil && o.err != nil && refused == nil {
		err = fmt.Errorf("connection step: %w", o.err)
	}
	return err
}

func awaitCustomer(ctx context.Context, q *Queries, conn Connection, attempts int32, step *CustomerStep) error {
	if _, err := q.SetConnectionPhase(ctx, SetConnectionPhaseParams{
		ID: conn.ID, Phase: string(ConnActionRequire), StepAttempts: attempts + 1,
		StepDelaySeconds: new(cleanupBackoff(attempts).Seconds()), ActionUrl: &step.URL, ActionLabel: &step.Label,
		WaitsIn: new(string(conn.stage())),
	}); err != nil {
		return fmt.Errorf("set connection phase: %w", err)
	}
	return nil
}

func cleanupBackoff(attempts int32) time.Duration {
	return arith.Doubled(10*time.Second, 5*time.Minute, int(attempts))
}

func (c *Compute) expirePending(conn Connection) outcome {
	return outcome{done: func(ctx context.Context, tx pgx.Tx, q *Queries) error {
		if conn.Active == nil {
			_, err := beginRemoval(ctx, tx, q, conn)
			return err
		}
		return retirePending(ctx, tx, q, conn)
	}}
}

func retirePending(ctx context.Context, tx pgx.Tx, q *Queries, conn Connection) error {
	if err := q.SetAuthorizationPhase(ctx, SetAuthorizationPhaseParams{ID: conn.Pending.ID, Phase: string(AuthRetiring), Slot: new(string(slotRetiring))}); err != nil {
		return fmt.Errorf("retire pending authorization: %w", err)
	}
	if err := setPhase(ctx, q, conn.ID, ConnRetiring, dueNow(), 0); err != nil {
		return err
	}
	return notifyChannel(ctx, tx, conn.ID)
}

func (c *Compute) drain(ctx context.Context, conn Connection) outcome {
	live, err := c.queries.ConnectionLiveHosts(ctx, &conn.ID)
	if err != nil {
		return outcome{err: fmt.Errorf("count live hosts: %w", err)}
	}
	if live == 0 {
		return moveTo(conn, ConnRevoking, dueNow())
	}
	action := c.instancesAction(conn)
	if conn.Active != nil {
		if ok, err := assumable(ctx, c.roleScope(conn, conn.Active)); !ok {
			return roleRefused(err, action)
		}
	}
	if conn.removalRequested == nil {
		return outcome{action: action}
	}
	if deadline := conn.removalRequested.Add(c.fleet.DrainWait); time.Now().Before(deadline) {
		return outcome{until: &deadline, action: action}
	}
	return outcome{err: &customerAction{label: action.Label, cause: errDrainTimeout}, action: action}
}

var errDrainTimeout = errors.New("the instances did not end within the drain's bound")

func (c *Compute) revoke(ctx context.Context, conn Connection) outcome {
	access := cmp.Or(conn.Active, conn.Pending)
	if access == nil {
		return c.finishRevoke(ctx, conn)
	}
	scope := c.roleScope(conn, access)
	if ok, err := assumable(ctx, scope); err != nil {
		return outcome{err: err}
	} else if !ok {
		if access.deleteRequested != nil {
			// A stack from a template that does not retain its role deleted
			// the role this removal acts through and ended DELETE_FAILED
			// (stackTemplate.retainsRole). Only the customer can delete it;
			// a retry after that is their word that they did.
			unfinished := conn.removalRequested == nil || access.deleteRequested.After(*conn.removalRequested)
			if unfinished && !templateRetainsRole(access.TemplateVersion) {
				s := stackOf(access)
				return roleRefused(nil, &CustomerStep{URL: s.action().URL, Label: "Finish deleting the stack " + s.name + " in AWS"})
			}
			if err := c.queries.StackDeleted(ctx, access.ID); err != nil {
				return outcome{err: fmt.Errorf("record stack deleted: %w", err)}
			}
		}
		return c.finishRevoke(ctx, conn)
	}
	if conn.Active != nil && conn.stage() == ConnRevoking {
		left, err := c.sweepInstances(ctx, scope, conn)
		if err != nil || left > 0 {
			return outcome{err: err, action: c.instancesAction(conn)}
		}
		if waiting, err := c.deleteNetworks(ctx, scope, conn); err != nil || waiting {
			return outcome{err: err, action: c.instancesAction(conn)}
		}
		// Deleting the stacks may strip the role's compute policy, which
		// the sweep needs.
		return moveTo(conn, ConnVerifying, dueNow())
	}
	stacks, err := c.queries.RemainingStacks(ctx, conn.ID)
	if err != nil {
		return outcome{err: fmt.Errorf("read stacks: %w", err)}
	}
	var last, waiting *connectionStack
	for _, row := range stacks {
		s := connectionStack{
			authorization: row.ID, region: row.Region, name: row.StackName, id: pick.Value(row.StackID),
			role: row.RoleArn, externalID: row.ExternalID, retainsRole: templateRetainsRole(pick.Value(row.TemplateVersion)),
		}
		if row.ID == access.ID {
			s.own = true
			last = &s
			continue
		}
		gone, err := c.deleteStack(ctx, scope, &s)
		if err != nil {
			return outcome{err: err, action: s.action()}
		}
		if !gone {
			waiting = &s
		}
	}
	switch {
	case waiting != nil:
		return outcome{action: waiting.action()}
	case last == nil:
		return c.finishRevoke(ctx, conn)
	}
	gone, err := c.deleteStack(ctx, scope, last)
	var refused *customerAction
	switch {
	case errors.As(err, &refused) && accessDenied(refused.cause) && access.deleteRequested != nil && last.retainsRole:
		// The role deleting itself lost its teardown policy before its
		// DeleteRole.
		return outcome{err: roleLeft(*last, refused.cause), action: last.action()}
	case errors.As(err, &refused) && accessDenied(refused.cause) && access.deleteRequested != nil:
		// CloudFormation removes the role's policies just before the role;
		// a later step finds the role gone.
		return outcome{err: refused.cause, action: last.action()}
	case err != nil || !gone && conn.stage() == ConnVerifying && access.deleteRequested != nil:
		return outcome{err: err, action: last.action()}
	case !gone:
		return moveTo(conn, ConnVerifying, new(10*time.Second))
	}
	return c.finishRevoke(ctx, conn)
}

func (c *Compute) deleteNetworks(ctx context.Context, scope awsScope, conn Connection) (waiting bool, err error) {
	shared, err := c.accountHostsElsewhere(ctx, conn)
	if err != nil || shared {
		return false, err
	}
	release, locked, err := c.networksLock(ctx)
	if err != nil || !locked {
		return !locked, err
	}
	defer func() { err = errors.Join(err, release()) }()
	regions, err := c.queries.ConnectionRegions(ctx, conn.ID)
	if err != nil {
		return false, fmt.Errorf("read connection regions: %w", err)
	}
	for _, region := range slices.Compact(slices.Sorted(slices.Values(append(regions, c.fleet.Regions...)))) {
		gone, err := c.deleteNetwork(ctx, scope, region)
		if err != nil {
			return false, err
		}
		waiting = waiting || !gone
	}
	return waiting, nil
}

func (c *Compute) sweepInstances(ctx context.Context, scope awsScope, conn Connection) (int, error) {
	regions, err := c.queries.ConnectionRegions(ctx, conn.ID)
	if err != nil {
		return 0, fmt.Errorf("read connection regions: %w", err)
	}
	left := 0
	for _, region := range regions {
		client := c.aws().ec2(scope, region)
		// A persistent Spot request relaunches the instance the sweep ends.
		requests, err := c.liveSpotRequests(ctx, client)
		if err != nil {
			return 0, refusedOr(err, "list spot requests in %s", region)
		}
		byHost := map[uuid.UUID][]string{}
		for _, r := range requests {
			if id, ok := hostTag(r.Tags); ok {
				byHost[id] = append(byHost[id], aws.ToString(r.SpotInstanceRequestId))
			}
		}
		owned, err := c.queries.ConnectionHostsAmong(ctx, ConnectionHostsAmongParams{Ids: slices.Collect(maps.Keys(byHost)), ConnectionID: &conn.ID})
		if err != nil {
			return 0, fmt.Errorf("read connection hosts: %w", err)
		}
		for _, id := range owned {
			for _, request := range byHost[id] {
				if err := endSpotRequest(ctx, client, request); err != nil {
					return 0, refusedOr(err, "cancel spot requests in %s", region)
				}
			}
		}
		hosts := map[uuid.UUID][]string{}
		for i, err := range instancesWhere(ctx, client, c.fleetFilter()) {
			if err != nil {
				return 0, refusedOr(err, "describe instances in %s", region)
			}
			if i.State == nil || i.State.Name == ec2types.InstanceStateNameTerminated || i.State.Name == ec2types.InstanceStateNameShuttingDown {
				continue
			}
			if id, ok := hostTag(i.Tags); ok {
				hosts[id] = append(hosts[id], aws.ToString(i.InstanceId))
			}
		}
		owned, err = c.queries.ConnectionHostsAmong(ctx, ConnectionHostsAmongParams{Ids: slices.Collect(maps.Keys(hosts)), ConnectionID: &conn.ID})
		if err != nil {
			return 0, fmt.Errorf("read connection hosts: %w", err)
		}
		var instances []string
		for _, id := range owned {
			instances = append(instances, hosts[id]...)
		}
		if len(instances) == 0 {
			continue
		}
		left += len(instances)
		if _, err := client.TerminateInstances(ctx, &ec2.TerminateInstancesInput{InstanceIds: instances}); err != nil &&
			awsCode(err) != "InvalidInstanceID.NotFound" {
			return 0, refusedOr(err, "terminate instances in %s", region)
		}
	}
	return left, nil
}

type connectionStack struct {
	authorization    uuid.UUID
	region, name     string
	id               string
	role, externalID string
	retainsRole      bool
	// own: the scope deleting the stack is its own role's session.
	own bool
}

func stackOf(a *Authorization) connectionStack {
	return connectionStack{
		authorization: a.ID, region: a.Region, name: a.StackName, id: a.StackID,
		role: a.RoleARN, externalID: a.externalID, retainsRole: templateRetainsRole(a.TemplateVersion),
	}
}

func (s connectionStack) action() *CustomerStep {
	return &CustomerStep{URL: stackURL(s.region, s.id, s.name), Label: "Delete the stack " + s.name + " in AWS"}
}

func (c *Compute) deleteStack(ctx context.Context, scope awsScope, s *connectionStack) (bool, error) {
	cf := c.aws().cloudFormation(scope, s.region)
	out, err := cf.DescribeStacks(ctx, &cloudformation.DescribeStacksInput{StackName: aws.String(cmp.Or(s.id, s.name))})
	gone := s.id == "" && awsCode(err) == "ValidationError"
	switch {
	case gone:
	case err != nil:
		return false, refusedOr(err, "describe stack %s", s.name)
	case len(out.Stacks) != 1:
		return false, fmt.Errorf("describe stack %s: CloudFormation listed %d stacks", s.name, len(out.Stacks))
	default:
		s.id = aws.ToString(out.Stacks[0].StackId)
		gone = out.Stacks[0].StackStatus == cftypes.StackStatusDeleteComplete
	}
	if gone {
		if s.retainsRole {
			if err := c.deleteRole(ctx, scope, s); err != nil {
				return false, err
			}
		}
		if err := c.queries.StackDeleted(ctx, s.authorization); err != nil {
			return false, fmt.Errorf("record stack deleted: %w", err)
		}
		return true, nil
	}
	stack := out.Stacks[0]
	if stack.StackStatus == cftypes.StackStatusDeleteInProgress {
		return false, nil
	}
	if _, err := cf.DeleteStack(ctx, &cloudformation.DeleteStackInput{StackName: aws.String(s.name)}); err != nil {
		return false, refusedOr(err, "delete stack %s", s.name)
	}
	if err := c.queries.StackDeleteRequested(ctx, StackDeleteRequestedParams{ID: s.authorization, StackID: s.id}); err != nil {
		return false, fmt.Errorf("record stack deletion: %w", err)
	}
	if stack.StackStatus == cftypes.StackStatusDeleteFailed {
		reason := cmp.Or(aws.ToString(stack.StackStatusReason), string(stack.StackStatus))
		return false, &customerAction{label: "AWS could not delete the stack " + s.name + ": " + reason, cause: errStackDeleteFailed}
	}
	return false, nil
}

var errStackDeleteFailed = errors.New("CloudFormation could not delete the stack")

// teardownPolicy is the connection role's policy that lets it delete its
// stacks and its connection's roles, itself included.
const teardownPolicy = "lazycloud-teardown"

// deleteRole deletes the connection role a deleted stack retained: its
// inline policies, then the role. A role deleting itself keeps
// teardownPolicy until its last call, and IAM may apply that policy's
// removal before the role's DeleteRole; the role then stays, granting
// nothing, until the customer deletes it.
func (c *Compute) deleteRole(ctx context.Context, scope awsScope, s *connectionStack) error {
	client, name := c.aws().iam(scope), roleName(s.role)
	var policies []string
	pages := iam.NewListRolePoliciesPaginator(client, &iam.ListRolePoliciesInput{RoleName: aws.String(name)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		switch {
		case awsCode(err) == "NoSuchEntity":
			return nil
		case s.own && accessDenied(err):
			return roleLeft(*s, err)
		case err != nil:
			return refusedOr(err, "list the policies of the role %s", name)
		}
		policies = append(policies, page.PolicyNames...)
	}
	if s.own && slices.Contains(policies, teardownPolicy) {
		policies = append(slices.DeleteFunc(policies, func(p string) bool { return p == teardownPolicy }), teardownPolicy)
	}
	for _, policy := range policies {
		_, err := client.DeleteRolePolicy(ctx, &iam.DeleteRolePolicyInput{RoleName: aws.String(name), PolicyName: aws.String(policy)})
		if s.own && policy == teardownPolicy {
			break
		}
		if err != nil && awsCode(err) != "NoSuchEntity" {
			return refusedOr(err, "delete the policy %s of the role %s", policy, name)
		}
	}
	_, err := client.DeleteRole(ctx, &iam.DeleteRoleInput{RoleName: aws.String(name)})
	switch {
	case err == nil, awsCode(err) == "NoSuchEntity":
		return nil
	case s.own && accessDenied(err):
		return roleLeft(*s, err)
	}
	return refusedOr(err, "delete the role %s", name)
}

func roleLeft(s connectionStack, cause error) *customerAction {
	name := roleName(s.role)
	return &customerAction{
		label: "Delete the role " + name + " in AWS", cause: cause,
		url: "https://us-east-1.console.aws.amazon.com/iam/home#/roles/details/" + url.PathEscape(name),
	}
}

func refusedOr(err error, format string, args ...any) error {
	what := fmt.Sprintf(format, args...)
	if accessDenied(err) {
		return &customerAction{label: "AWS refused to " + what, cause: err}
	}
	return fmt.Errorf("%s: %w", what, err)
}

func (c *Compute) roleScope(conn Connection, a *Authorization) awsScope {
	return c.aws().assume(a.RoleARN, a.externalID, "lazycloud-cleanup-"+conn.ID.String()[:8], conn.ID.String())
}

func assumable(ctx context.Context, scope awsScope) (bool, error) {
	if _, err := scope.credentials.Retrieve(ctx); err != nil {
		if accessDenied(err) {
			return false, nil
		}
		return false, fmt.Errorf("assume the connection role: %w", err)
	}
	return true, nil
}

func (c *Compute) finishRevoke(ctx context.Context, conn Connection) outcome {
	if err := c.unshareImages(ctx, conn); err != nil {
		return outcome{err: err}
	}
	live, err := c.queries.ConnectionLiveHosts(ctx, &conn.ID)
	if err == nil && live > 0 {
		err = fmt.Errorf("the connection still has %d live hosts", live)
	}
	if err != nil {
		return outcome{err: err, action: c.instancesAction(conn)}
	}
	return outcome{done: func(ctx context.Context, _ pgx.Tx, q *Queries) error {
		if err := q.DeleteConnection(ctx, conn.ID); err != nil {
			return fmt.Errorf("delete connection: %w", err)
		}
		return nil
	}}
}

func (c *Compute) accountHostsElsewhere(ctx context.Context, conn Connection) (bool, error) {
	others, err := c.queries.OtherConnectionsOfAWSAccount(ctx, OtherConnectionsOfAWSAccountParams{AwsAccountID: conn.AWSAccountID, ID: conn.ID})
	if err != nil {
		return false, fmt.Errorf("read connections of the account: %w", err)
	}
	return slices.ContainsFunc(others, func(o OtherConnectionsOfAWSAccountRow) bool {
		return hostsWorkloads(ConnectionPhase(o.Phase), AuthorizationPhase(o.AuthorizationPhase))
	}), nil
}

func (c *Compute) unshareImages(ctx context.Context, conn Connection) error {
	if c.fleet.Images == nil || conn.Active == nil {
		return nil
	}
	shared, err := c.accountHostsElsewhere(ctx, conn)
	if err != nil || shared {
		return err
	}
	regions := map[string]bool{}
	for _, byRegion := range []map[string]string{c.fleet.Images.CPU, c.fleet.Images.GPU, c.fleet.Images.CPUArm64} {
		for region := range byRegion {
			regions[region] = true
		}
	}
	for _, region := range c.fleet.Regions {
		regions[region] = true
	}
	for region := range regions {
		client := c.aws().ec2(c.platformAccount(false).scope, region)
		pages := ec2.NewDescribeImagesPaginator(client, &ec2.DescribeImagesInput{
			Owners: []string{"self"}, ExecutableUsers: []string{conn.AWSAccountID},
		})
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				return fmt.Errorf("describe images shared in %s: %w", region, err)
			}
			for _, image := range page.Images {
				_, err := client.ModifyImageAttribute(ctx, &ec2.ModifyImageAttributeInput{
					ImageId: image.ImageId,
					LaunchPermission: &ec2types.LaunchPermissionModifications{
						Remove: []ec2types.LaunchPermission{{UserId: aws.String(conn.AWSAccountID)}},
					},
				})
				if err != nil && !strings.HasPrefix(awsCode(err), "InvalidAMIID") {
					return fmt.Errorf("remove launch permission on %s: %w", aws.ToString(image.ImageId), err)
				}
			}
		}
	}
	return nil
}

func (c *Compute) retire(ctx context.Context, conn Connection) outcome {
	a := conn.Retiring
	if a != nil && conn.Active != nil {
		live, err := c.drainAuthorization(ctx, a.ID)
		if err != nil || live > 0 {
			return outcome{err: err, action: c.instancesAction(conn)}
		}
		if a.Mode == ModeManagedStack {
			s := stackOf(a)
			scope := c.roleScope(conn, conn.Active)
			if ok, err := assumable(ctx, scope); !ok {
				return roleRefused(err, s.action())
			}
			if gone, err := c.deleteStack(ctx, scope, &s); err != nil || !gone {
				return outcome{err: err, action: s.action()}
			}
		}
	}
	return outcome{done: func(ctx context.Context, _ pgx.Tx, q *Queries) error {
		if a != nil {
			if err := q.SetAuthorizationPhase(ctx, SetAuthorizationPhaseParams{ID: a.ID, Phase: string(AuthRetired)}); err != nil {
				return fmt.Errorf("retire authorization: %w", err)
			}
		}
		return setPhase(ctx, q, conn.ID, ConnReady, nil, 0)
	}}
}

func (c *Compute) drainAuthorization(ctx context.Context, authorization uuid.UUID) (int, error) {
	var live int
	err := inTx(ctx, c, func(tx pgx.Tx) error {
		q := c.queries.WithTx(tx)
		drained, err := q.DrainAuthorizationHosts(ctx, &authorization)
		if err != nil {
			return fmt.Errorf("drain hosts: %w", err)
		}
		for _, h := range drained {
			if err := c.containers.DrainHostContainers(ctx, tx, HostID(h)); err != nil {
				return err
			}
		}
		n, err := q.AuthorizationLiveHosts(ctx, &authorization)
		live = int(n)
		if err != nil {
			return fmt.Errorf("count hosts: %w", err)
		}
		return nil
	})
	return live, err
}

func (c *Compute) instancesAction(conn Connection) *CustomerStep {
	region := connectionRegion
	if conn.Active != nil {
		region = conn.Active.Region
	}
	return &CustomerStep{
		URL:   fmt.Sprintf("https://%s.console.aws.amazon.com/ec2/home?region=%s#Instances:tag:%s=%s", region, region, tagFleet, url.QueryEscape(c.fleet.Name)),
		Label: "Terminate LazyCloud's instances in AWS",
	}
}

func instanceURL(region, instance string) string {
	return fmt.Sprintf("https://%s.console.aws.amazon.com/ec2/home?region=%s#InstanceDetails:instanceId=%s", region, region, url.QueryEscape(instance))
}

func stacksURL(region string) string {
	return fmt.Sprintf("https://%s.console.aws.amazon.com/cloudformation/home?region=%s#/stacks", region, region)
}

func stackURL(region, id, name string) string {
	if id != "" {
		return stacksURL(region) + "/stackinfo?stackId=" + url.QueryEscape(id)
	}
	return stacksURL(region) + "?filteringText=" + url.QueryEscape(name)
}

func hostTag(tags []ec2types.Tag) (uuid.UUID, bool) {
	for _, t := range tags {
		if aws.ToString(t.Key) == tagHost {
			id, err := uuid.Parse(aws.ToString(t.Value))
			return id, err == nil
		}
	}
	return uuid.UUID{}, false
}
