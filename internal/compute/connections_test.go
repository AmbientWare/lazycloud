package compute_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/compute/ec2fake"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/storage/storagetest"
)

const platformPrincipal = "arn:aws:iam::999988887777:role/lazycloud-platform"

// customerAWS is what customer accounts hold, served through the emulator:
// roles the platform may assume and the connection stacks CloudFormation
// made. STS answers AssumeRole on a role that does not exist, or with the
// wrong external ID, with AccessDenied, and CloudFormation answers
// DescribeStacks on a stack name it has no live stack of with
// ValidationError, as their API references record. Deleting a stack
// removes the role it made unless its template retains the role; deleted
// through that role's own session, such a stack ends DELETE_FAILED, as
// production recorded, since the role's deletion ends the session
// CloudFormation deletes with. A role's session may call what the
// statements of its inline policies grant, conditions aside, except those
// only CloudFormation may use. IAM applies a policy's removal to
// authorization later than to the role, or at once with immediate, and
// refuses to delete a role that keeps a policy.
type customerAWS struct {
	mu         sync.Mutex
	roles      map[string]*role
	stacks     map[string]*cfnStack
	failDelete map[string]bool
	immediate  bool
	vpcs       *fakeVPCs
}

type role struct {
	externalID string
	open       bool
	policies   map[string][]grant
	granting   map[string][]grant
	stripped   map[string][]grant
}

type grant struct{ actions, resources []string }

func globMatch(patterns []string, s string) bool {
	return slices.ContainsFunc(patterns, func(p string) bool {
		return regexp.MustCompile("^" + strings.ReplaceAll(regexp.QuoteMeta(p), `\*`, ".*") + "$").MatchString(s)
	})
}

// allowed reports whether the session with the access key may call action
// on resource.
func (c *customerAWS) allowed(accessKey, action, resource string) bool {
	for arn, r := range c.roles {
		if assumedKey(arn) != accessKey {
			continue
		}
		for _, grants := range r.granting {
			for _, g := range grants {
				if globMatch(g.actions, action) && globMatch(g.resources, resource) {
					return true
				}
			}
		}
	}
	return false
}

func assumedKey(roleARN string) string {
	account := strings.Split(roleARN, ":")[4]
	return "ASIA-" + account + "-" + roleNameOf(roleARN)
}

func newCustomerAWS(e *ec2fake.Emulator) *customerAWS {
	c := &customerAWS{roles: map[string]*role{}, stacks: map[string]*cfnStack{}, failDelete: map[string]bool{}}
	e.On("AssumeRole", func(call ec2fake.Call) ec2fake.Reply {
		c.mu.Lock()
		defer c.mu.Unlock()
		arn, external := call.Form.Get("RoleArn"), call.Form.Get("ExternalId")
		r, ok := c.roles[arn]
		if call.AccessKey != platformAccessKey || !ok || (!r.open && (external == "" || external != r.externalID)) {
			return ec2fake.QueryError(http.StatusForbidden, "AccessDenied",
				"User: "+platformPrincipal+" is not authorized to perform: sts:AssumeRole on resource: "+arn)
		}
		return assumeRoleReply(assumedKey(arn), arn, call.Form.Get("RoleSessionName"))
	})
	e.On("GetCallerIdentity", func(call ec2fake.Call) ec2fake.Reply {
		parts := strings.SplitN(call.AccessKey, "-", 3)
		if len(parts) != 3 {
			return ec2fake.QueryError(http.StatusForbidden, "InvalidClientTokenId", "The security token included in the request is invalid")
		}
		return callerIdentityReply(parts[1], "arn:aws:sts::"+parts[1]+":assumed-role/"+parts[2]+"/lazycloud", "AROAEXAMPLE:lazycloud")
	})
	// CloudFormation reads a deleted stack by its id, as DELETE_COMPLETE,
	// but not by its name.
	e.On("DescribeStacks", func(call ec2fake.Call) ec2fake.Reply {
		c.mu.Lock()
		defer c.mu.Unlock()
		named := call.Form.Get("StackName")
		s, ok := c.stacks[named]
		for _, byID := range c.stacks {
			if byID.ID == named {
				s, ok = byID, true
			}
		}
		if ok && strings.HasPrefix(call.AccessKey, "ASIA-") && !c.allowed(call.AccessKey, "cloudformation:DescribeStacks", s.ID) {
			return ec2fake.QueryError(http.StatusForbidden, "AccessDenied", "User is not authorized to perform: cloudformation:DescribeStacks")
		}
		if !ok || !strings.HasPrefix(call.AccessKey, "ASIA-") || s.Name == named && s.Status == "DELETE_COMPLETE" {
			return ec2fake.QueryError(http.StatusBadRequest, "ValidationError", "Stack with id "+named+" does not exist")
		}
		return describeStacksReply(*s)
	})
	e.On("DescribeStackEvents", func(call ec2fake.Call) ec2fake.Reply {
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, s := range c.stacks {
			if s.ID == call.Form.Get("StackName") {
				return describeStackEventsReply(*s)
			}
		}
		return ec2fake.QueryError(http.StatusBadRequest, "ValidationError", "Stack ["+call.Form.Get("StackName")+"] does not exist")
	})
	e.On("DeleteStack", func(call ec2fake.Call) ec2fake.Reply {
		c.mu.Lock()
		defer c.mu.Unlock()
		name := call.Form.Get("StackName")
		if s, ok := c.stacks[name]; ok {
			if !c.allowed(call.AccessKey, "cloudformation:DeleteStack", s.ID) {
				return ec2fake.QueryError(http.StatusForbidden, "AccessDenied", "User is not authorized to perform: cloudformation:DeleteStack")
			}
			role := s.Outputs["ConnectionRoleArn"]
			s.StatusReason = ""
			switch {
			case c.failDelete[name]:
				s.Status, s.StatusReason = "DELETE_FAILED", "The following resource(s) failed to delete: [NodeRole]. "
			case s.RetainsRole:
				s.Status = "DELETE_COMPLETE"
			case call.AccessKey == assumedKey(role):
				s.Status = "DELETE_FAILED"
				delete(c.roles, role)
			default:
				s.Status = "DELETE_COMPLETE"
				delete(c.roles, role)
			}
		}
		return deleteStackReply()
	})
	e.On("DescribeInstances", func(call ec2fake.Call) ec2fake.Reply {
		c.mu.Lock()
		defer c.mu.Unlock()
		if !c.allowed(call.AccessKey, "ec2:DescribeInstances", "*") {
			return ec2fake.Error(http.StatusForbidden, "UnauthorizedOperation", "You are not authorized to perform this operation.")
		}
		return ec2fake.DescribeInstancesReply()
	})
	// target resolves the role an IAM call names, in the caller's account,
	// and whether the caller may call the action on it.
	target := func(call ec2fake.Call) (string, *role, ec2fake.Reply, bool) {
		account := strings.SplitN(call.AccessKey, "-", 3)[1]
		arn := "arn:aws:iam::" + account + ":role/" + call.Form.Get("RoleName")
		if !c.allowed(call.AccessKey, "iam:"+call.Action, arn) {
			return "", nil, ec2fake.QueryError(http.StatusForbidden, "AccessDenied", "User is not authorized to perform: iam:"+call.Action+" on resource: "+arn), false
		}
		r, ok := c.roles[arn]
		if !ok {
			return "", nil, ec2fake.QueryError(http.StatusNotFound, "NoSuchEntity", "The role with name "+call.Form.Get("RoleName")+" cannot be found."), false
		}
		return arn, r, ec2fake.Reply{}, true
	}
	e.On("ListRolePolicies", func(call ec2fake.Call) ec2fake.Reply {
		c.mu.Lock()
		defer c.mu.Unlock()
		_, r, refused, ok := target(call)
		if !ok {
			return refused
		}
		var b strings.Builder
		for _, p := range slices.Sorted(maps.Keys(r.policies)) {
			b.WriteString("<member>" + ec2fake.Esc(p) + "</member>")
		}
		return ec2fake.OK(`<ListRolePoliciesResponse><ListRolePoliciesResult><PolicyNames>` + b.String() +
			`</PolicyNames><IsTruncated>false</IsTruncated></ListRolePoliciesResult></ListRolePoliciesResponse>`)
	})
	e.On("DeleteRolePolicy", func(call ec2fake.Call) ec2fake.Reply {
		c.mu.Lock()
		defer c.mu.Unlock()
		_, r, refused, ok := target(call)
		if !ok {
			return refused
		}
		delete(r.policies, call.Form.Get("PolicyName"))
		if c.immediate {
			delete(r.granting, call.Form.Get("PolicyName"))
		}
		return ec2fake.OK(`<DeleteRolePolicyResponse></DeleteRolePolicyResponse>`)
	})
	e.On("DeleteRole", func(call ec2fake.Call) ec2fake.Reply {
		c.mu.Lock()
		defer c.mu.Unlock()
		arn, r, refused, ok := target(call)
		switch {
		case !ok:
			return refused
		case len(r.policies) > 0:
			return ec2fake.QueryError(http.StatusConflict, "DeleteConflict", "Cannot delete entity, must delete policies first.")
		}
		delete(c.roles, arn)
		return ec2fake.OK(`<DeleteRoleResponse></DeleteRoleResponse>`)
	})
	c.vpcs = newFakeVPCs(e)
	return c
}

func roleNameOf(arn string) string { return arn[strings.LastIndex(arn, "/")+1:] }

// stackTemplateAt reads the connection template a console link names by
// its digest: whether deleting the stack retains the connection role, and
// what the role's inline policies grant with the link's parameters.
func stackTemplateAt(t *testing.T, stack quickCreate) (retainsRole bool, policies map[string][]grant) {
	t.Helper()
	files, err := os.ReadDir("connection_templates")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		body, err := os.ReadFile("connection_templates/" + f.Name())
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(body)
		if !strings.HasSuffix(stack.templateURL, "/connection/"+hex.EncodeToString(sum[:])+".json") {
			continue
		}
		var template struct {
			Resources struct {
				ConnectionRole struct {
					DeletionPolicy string
					Properties     struct {
						Policies []struct {
							PolicyName     string
							PolicyDocument struct {
								Statement []struct {
									Action    any
									Resource  any
									Condition map[string]map[string]any
								}
							}
						}
					}
				}
			}
		}
		if err := json.Unmarshal(body, &template); err != nil {
			t.Fatal(err)
		}
		vars := regexp.MustCompile(`\$\{([^}]+)\}`)
		sub := func(v any) []string {
			var raw []any
			switch v := v.(type) {
			case []any:
				raw = v
			default:
				raw = []any{v}
			}
			var out []string
			for _, r := range raw {
				switch r := r.(type) {
				case string:
					out = append(out, r)
				case map[string]any:
					out = append(out, vars.ReplaceAllStringFunc(r["Fn::Sub"].(string), func(m string) string {
						switch name := m[2 : len(m)-1]; name {
						case "AWS::Partition":
							return "aws"
						case "AWS::AccountId":
							return stack.params["TargetAccountId"]
						default:
							return stack.params[name]
						}
					}))
				}
			}
			return out
		}
		policies = map[string][]grant{}
		for _, p := range template.Resources.ConnectionRole.Properties.Policies {
			for _, s := range p.PolicyDocument.Statement {
				if _, viaStack := s.Condition["StringEquals"]["aws:CalledViaFirst"]; viaStack {
					continue
				}
				policies[p.PolicyName] = append(policies[p.PolicyName], grant{actions: sub(s.Action), resources: sub(s.Resource)})
			}
		}
		return template.Resources.ConnectionRole.DeletionPolicy == "Retain", policies
	}
	t.Fatalf("no connection template has the digest in %s", stack.templateURL)
	return false, nil
}

type quickCreate struct {
	stackName, templateURL string
	params                 map[string]string
}

func quickCreateOf(t *testing.T, consoleURL string) quickCreate {
	t.Helper()
	_, fragment, ok := strings.Cut(consoleURL, "#/stacks/quickcreate?")
	if !ok || !strings.HasPrefix(consoleURL, "https://us-east-2.console.aws.amazon.com/cloudformation/home?region=us-east-2#") {
		t.Fatalf("console URL %q is not a us-east-2 CloudFormation quick-create link", consoleURL)
	}
	query, err := url.ParseQuery(fragment)
	if err != nil {
		t.Fatal(err)
	}
	q := quickCreate{stackName: query.Get("stackName"), templateURL: query.Get("templateURL"), params: map[string]string{}}
	for key := range query {
		if name, ok := strings.CutPrefix(key, "param_"); ok {
			q.params[name] = query.Get(key)
		}
	}
	return q
}

func (c *customerAWS) authorize(t *testing.T, o owners, conn compute.Connection, r role) {
	t.Helper()
	view := o.compute.View(conn)
	if view.ConsoleURL == nil || conn.Pending == nil {
		t.Fatalf("connection %s waits for no stack", conn.Phase)
	}
	stack := quickCreateOf(t, *view.ConsoleURL)
	account := stack.params["TargetAccountId"]
	if r.externalID == "" && !r.open {
		r.externalID = stack.params["ExternalId"]
	}
	retains, policies := stackTemplateAt(t, stack)
	r.policies, r.granting = policies, maps.Clone(policies)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.roles["arn:aws:iam::"+account+":role/"+stack.params["ConnectionRoleName"]] = &r
	c.stacks[stack.stackName] = &cfnStack{
		Name: stack.stackName, Status: "CREATE_COMPLETE", RetainsRole: retains,
		ID: "arn:aws:cloudformation:us-east-2:" + account + ":stack/" + stack.stackName + "/" + uuid.NewString(),
		Outputs: map[string]string{
			"ConnectionRoleArn":       "arn:aws:iam::" + account + ":role/" + stack.params["ConnectionRoleName"],
			"NodeInstanceProfileName": stack.params["NodeInstanceProfileName"],
			"NodeRoleArn":             "arn:aws:iam::" + account + ":role/" + stack.params["NodeRoleName"],
		},
	}
}

func (c *customerAWS) deleteStack(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stacks[name].Status = "DELETE_COMPLETE"
	if !c.stacks[name].RetainsRole {
		delete(c.roles, c.stacks[name].Outputs["ConnectionRoleArn"])
	}
}

func (c *customerAWS) hasRole(arn string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.roles[arn]
	return ok
}

func (c *customerAWS) fromOldTemplate(t *testing.T, o owners, conn compute.Connection) {
	t.Helper()
	body, err := os.ReadFile("connection_templates/2026-12-07.v2.json")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	dbtest.Exec(t, o.pool, "update cloud_authorizations set template_version = '2026-12-07.v2', template_sha256 = $2 where id = $1",
		conn.Active.ID, hex.EncodeToString(sum[:]))
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stacks[conn.Active.StackName].RetainsRole = false
}

func (c *customerAWS) finishFailedDeletes() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range c.stacks {
		if s.Status == "DELETE_FAILED" {
			s.Status = "DELETE_COMPLETE"
			delete(c.roles, s.Outputs["ConnectionRoleArn"])
		}
	}
}

func (c *customerAWS) stripPolicy(arn string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.roles[arn]
	r.stripped, r.policies, r.granting = r.policies, map[string][]grant{}, map[string][]grant{}
}

func (c *customerAWS) restorePolicy(arn string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.roles[arn]
	r.policies, r.granting = r.stripped, maps.Clone(r.stripped)
}

// policiesOf lists the role's inline policies, and false once the role is
// gone.
func (c *customerAWS) policiesOf(arn string) ([]string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r, ok := c.roles[arn]
	if !ok {
		return nil, false
	}
	return slices.Sorted(maps.Keys(r.policies)), true
}

func (c *customerAWS) deleteRole(arn string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.roles, arn)
}

func (c *customerAWS) setStatus(name, status string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stacks[name].Status = status
}

func connectionFleet(t *testing.T) (owners, *ec2fake.Emulator, *customerAWS) {
	t.Helper()
	emulator := ec2fake.NewEmulator(t)
	o := newOwners(t, fleetConfig(emulatorFleet(emulator, compute.Fleet{PrincipalARN: platformPrincipal, BucketPrefix: "lazycloud-ws-test"})))
	return o, emulator, newCustomerAWS(emulator)
}

func connect(t *testing.T, o owners, account identity.UserID, awsAccount string) compute.Connection {
	t.Helper()
	conn, err := o.compute.Connect(t.Context(), account, compute.ConnectRequest{AWSAccountID: awsAccount})
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

func validate(t *testing.T, o owners, account identity.UserID) compute.Connection {
	t.Helper()
	conn, err := o.compute.Validate(t.Context(), account)
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	return conn
}

func connected(t *testing.T, o owners, customer *customerAWS, account identity.UserID) compute.Connection {
	t.Helper()
	customer.authorize(t, o, connect(t, o, account, "111111111111"), role{})
	conn := validate(t, o, account)
	if conn.Phase != compute.ConnReady {
		t.Fatalf("connection %s (%+v), want ready", conn.Phase, conn.Pending)
	}
	setNetworks(t, o, conn.ID.String(), customerNetworks())
	return conn
}

func customerNetworks() map[string]compute.Network {
	return map[string]compute.Network{
		"us-east-2": {VPCID: "vpc-customer", SecurityGroupID: "sg-customer", Subnets: []compute.Subnet{
			{ID: "subnet-a", Zone: "us-east-2a", ZoneID: "use2-az1"},
			{ID: "subnet-b", Zone: "us-east-2b", ZoneID: "use2-az2"},
			{ID: "subnet-c", Zone: "us-east-2c", ZoneID: "use2-az3"},
		}},
	}
}

func advance(t *testing.T, o owners) {
	t.Helper()
	if _, err := o.compute.AdvanceConnections(t.Context(), discard()); err != nil {
		t.Fatal(err)
	}
}

func due(t *testing.T, o owners, conn compute.Connection) {
	t.Helper()
	dbtest.Exec(t, o.pool, "update cloud_connections set next_step_at = now() where id = $1", conn.ID)
}

func removeAll(t *testing.T, o owners, customer *customerAWS, account identity.UserID, conn compute.Connection) {
	t.Helper()
	for n := 0; n < 15 && phaseOf(t, o, account) != ""; n++ {
		if phaseOf(t, o, account) == compute.ConnActionRequire {
			customer.finishFailedDeletes()
			if _, err := o.compute.Retry(t.Context(), account); err != nil {
				t.Fatal(err)
			}
		}
		due(t, o, conn)
		advance(t, o)
	}
	if phase := phaseOf(t, o, account); phase != "" {
		t.Fatalf("the connection is %s, want removed", phase)
	}
}

func current(t *testing.T, o owners, account identity.UserID) *compute.Connection {
	t.Helper()
	conn, err := o.compute.AccountConnection(t.Context(), account)
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

func TestConnectingAWSNeedsThePlanThatIncludesIt(t *testing.T) {
	t.Parallel()
	o, _, _ := connectionFleet(t)
	free := identity.UserID(dbtest.One[uuid.UUID](t, o.pool, "insert into users (email) values ('free@example.com') returning id"))
	if _, err := o.compute.Connect(t.Context(), free, compute.ConnectRequest{AWSAccountID: "111111111111"}); apitypes.CodeOf(err) != apitypes.PaymentRequired {
		t.Fatalf("a Free account connected AWS: %v", err)
	}
	if n := dbtest.One[int](t, o.pool, "select count(*)::int from cloud_connections"); n != 0 {
		t.Fatalf("%d connections recorded", n)
	}
}

func TestOnlyAnAuthorizationFromATemplateThatGrantsVolumesCanKeepBlockVolumes(t *testing.T) {
	t.Parallel()
	o, _, customer := connectionFleet(t)
	conn := connected(t, o, customer, newUser(t, o.pool, "alice@example.com"))
	can := func() bool {
		t.Helper()
		account, err := o.compute.ConnectedAccount(t.Context(), conn.ID)
		if err != nil {
			t.Fatal(err)
		}
		return account.Can(compute.CapabilityBlockVolumes)
	}
	if !can() {
		t.Fatal("an account connected on the current template cannot keep block volumes")
	}
	dbtest.Exec(t, o.pool, "update cloud_authorizations set capabilities = default where connection_id = $1", conn.ID)
	if can() {
		t.Fatal("an authorization recorded before templates granted volumes can keep block volumes")
	}
}

func TestConnectionRoleStorageIsScopedToItsOwnBuckets(t *testing.T) {
	t.Parallel()
	var template struct {
		Resources map[string]struct {
			Properties struct {
				Policies []struct {
					PolicyDocument struct {
						Statement []struct {
							Action    any
							Resource  any
							Condition struct {
								StringEquals map[string]any
							}
						}
					}
				}
			}
		}
	}
	if err := json.Unmarshal(connectionTemplate(t), &template); err != nil {
		t.Fatal(err)
	}
	buckets := "arn:${AWS::Partition}:s3:::${BucketPrefix}-${AWS::AccountId}-*"
	scoped := map[string]bool{}
	for name, resource := range template.Resources {
		for _, policy := range resource.Properties.Policies {
			for _, statement := range policy.PolicyDocument.Statement {
				actions, _ := statement.Action.([]any)
				if action, ok := statement.Action.(string); ok {
					actions = []any{action}
				}
				for _, raw := range actions {
					action, ok := raw.(string)
					if !ok {
						t.Fatalf("%s names a non-string IAM action %v", name, raw)
					}
					if !strings.HasPrefix(action, "s3:") {
						continue
					}
					sub, _ := statement.Resource.(map[string]any)
					arn, _ := sub["Fn::Sub"].(string)
					if arn != buckets && arn != buckets+"/*" {
						t.Errorf("%s grants %s on %v", name, action, statement.Resource)
					}
					if owner, _ := statement.Condition.StringEquals["s3:ResourceAccount"].(map[string]any); owner["Ref"] != "AWS::AccountId" {
						t.Errorf("%s grants %s on buckets of account %q, want the stack's own", name, action, owner)
					}
					scoped[arn] = true
				}
			}
		}
	}
	if !scoped[buckets] || !scoped[buckets+"/*"] {
		t.Fatalf("the template grants storage on %v, want the account's buckets and their objects", scoped)
	}
}

func connectionTemplate(t *testing.T) []byte {
	t.Helper()
	body, err := os.ReadFile("connection_templates/2026-12-13.v3.json")
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestConnectLinksTheConsoleToThePublishedTemplate(t *testing.T) {
	t.Parallel()
	store := storagetest.Config(t)
	o := newOwners(t, fleetConfig(compute.Fleet{
		PrincipalARN: platformPrincipal, BucketPrefix: "lazycloud-ws-test", TemplateBucket: store.Bucket,
		AWS:       aws.Config{Region: store.Region, Credentials: credentials.NewStaticCredentialsProvider(store.AccessKeyID, store.SecretAccessKey, "")},
		Endpoints: compute.Endpoints{S3: store.Endpoint},
	}))
	if err := o.compute.PublishConnectionTemplate(t.Context()); err != nil {
		t.Fatal(err)
	}
	conn := connect(t, o, newUser(t, o.pool, "alice@example.com"), "111111111111")
	stack := quickCreateOf(t, *o.compute.View(conn).ConsoleURL)

	sum := sha256.Sum256(connectionTemplate(t))
	key := "connection/" + hex.EncodeToString(sum[:]) + ".json"
	if want := "https://" + store.Bucket + ".s3." + store.Region + ".amazonaws.com/" + key; stack.templateURL != want {
		t.Fatalf("templateURL %s, want %s", stack.templateURL, want)
	}
	out, err := storagetest.Client().GetObject(t.Context(), &s3.GetObjectInput{Bucket: &store.Bucket, Key: &key})
	if err != nil {
		t.Fatalf("read the published template: %v", err)
	}
	defer func() { _ = out.Body.Close() }()
	published, err := io.ReadAll(out.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(published, connectionTemplate(t)) {
		t.Fatal("the published template differs from the connection template")
	}

	var template struct {
		Parameters map[string]struct {
			AllowedPattern string
			MinLength      int
		}
	}
	if err := json.Unmarshal(connectionTemplate(t), &template); err != nil {
		t.Fatal(err)
	}
	for name, p := range template.Parameters {
		value, ok := stack.params[name]
		if !ok || len(value) < p.MinLength || (p.AllowedPattern != "" && !regexp.MustCompile(p.AllowedPattern).MatchString(value)) {
			t.Errorf("parameter %s = %q (given %t), want a value the template accepts", name, value, ok)
		}
	}
	for name := range stack.params {
		if _, ok := template.Parameters[name]; !ok {
			t.Errorf("the link sets %s, which the template does not declare", name)
		}
	}
	if stack.stackName != conn.Pending.StackName || stack.params["ConnectionRoleName"] != conn.Pending.StackName {
		t.Errorf("stack %s with role %s, want both named %s", stack.stackName, stack.params["ConnectionRoleName"], conn.Pending.StackName)
	}
}

func TestValidationProvesTheRole(t *testing.T) {
	t.Parallel()
	o, _, customer := connectionFleet(t)
	ready, denied, open, drifted := newUser(t, o.pool, "ready@example.com"), newUser(t, o.pool, "denied@example.com"),
		newUser(t, o.pool, "open@example.com"), newUser(t, o.pool, "drifted@example.com")

	conn := connected(t, o, customer, ready)
	if conn.Active == nil || conn.Active.Phase != compute.AuthReady || conn.Pending != nil || !conn.HostsWorkloads() {
		t.Fatalf("validated connection %+v", conn)
	}

	connect(t, o, denied, "222222222222")
	if conn := validate(t, o, denied); conn.Phase != compute.ConnAwaiting || code(conn.Pending) != compute.ErrAssumeRoleDenied {
		t.Fatalf("role not created yet: %s %v, want awaiting_authorization with assume_role_denied", conn.Phase, code(conn.Pending))
	}
	customer.authorize(t, o, connect(t, o, open, "333333333333"), role{open: true})
	if conn := validate(t, o, open); conn.Phase == compute.ConnReady || code(conn.Pending) != compute.ErrExternalIDOpen {
		t.Fatalf("role open to any external ID: %s %v, want external_id_not_enforced", conn.Phase, code(conn.Pending))
	}
	pending := connect(t, o, drifted, "444444444444")
	customer.authorize(t, o, pending, role{})
	customer.setStatus(pending.Pending.StackName, "CREATE_IN_PROGRESS")
	if conn := validate(t, o, drifted); conn.Phase != compute.ConnAwaiting {
		t.Fatalf("stack still creating: %s %v, want awaiting_authorization", conn.Phase, code(conn.Pending))
	}
	customer.setStatus(pending.Pending.StackName, "ROLLBACK_IN_PROGRESS")
	failed := validate(t, o, drifted)
	if failed.Phase != compute.ConnAwaiting {
		t.Fatalf("stack failed: %s, want awaiting_authorization", failed.Phase)
	}
	customer.authorize(t, o, failed, role{})
	if conn := validate(t, o, drifted); conn.Phase != compute.ConnReady {
		t.Fatalf("after the failed stack was created again: %s %v, want ready", conn.Phase, code(conn.Pending))
	}
}

func code(a *compute.Authorization) compute.AuthorizationError {
	if a == nil || a.ErrorCode == nil {
		return ""
	}
	return *a.ErrorCode
}

func TestReconnectRetiresTheReplacedStack(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	o, emulator, customer := connectionFleet(t)
	customer.immediate = true
	alice := newUser(t, o.pool, "alice@example.com")
	first := connected(t, o, customer, alice)

	conn, err := o.compute.Reconnect(ctx, alice, "")
	if err != nil {
		t.Fatal(err)
	}
	if conn.Phase != compute.ConnReconnecting || conn.Pending == nil || conn.Pending.Generation != 2 || !conn.HostsWorkloads() {
		t.Fatalf("reconnect: %s pending %+v, want a second generation while the first keeps serving", conn.Phase, conn.Pending)
	}
	customer.authorize(t, o, conn, role{})
	conn = validate(t, o, alice)
	if conn.Phase != compute.ConnRetiring || conn.Active == nil || conn.Active.Generation != 2 || conn.Retiring == nil {
		t.Fatalf("after validating the replacement: %s active %+v retiring %+v", conn.Phase, conn.Active, conn.Retiring)
	}
	host := compute.NewTestHost(t, o.pool, compute.TestHost{Kind: compute.KindConnection, Provider: compute.ProviderAWS, Region: "us-east-2", InstanceID: "i-0000000000000f001"})
	reserve := compute.NewTestHost(t, o.pool, compute.TestHost{Kind: compute.KindConnection, Provider: compute.ProviderAWS, Phase: compute.PhaseStopped,
		Region: "us-east-2", InstanceID: "i-0000000000000f002"})
	dbtest.Exec(t, o.pool, "update hosts set connection_id = $1, authorization_id = $2 where id = any($3)", conn.ID, first.Active.ID,
		[]uuid.UUID{uuid.UUID(host), uuid.UUID(reserve)})
	advance(t, o)
	if phase, _ := hostPhase(t, o.pool, host); phase != string(compute.PhaseDraining) || len(emulator.Calls("DeleteStack")) != 0 {
		t.Fatalf("with a host on the old role: host %s, %d DeleteStack calls; want it draining and the stack kept", phase, len(emulator.Calls("DeleteStack")))
	}
	if phase, _ := hostPhase(t, o.pool, reserve); phase != string(compute.PhaseTerminating) {
		t.Fatalf("stopped reserve on the old role is %s, want terminating", phase)
	}
	dbtest.Exec(t, o.pool, "update hosts set phase = 'deleted' where id = any($1)", []uuid.UUID{uuid.UUID(host), uuid.UUID(reserve)})
	due(t, o, conn)
	advance(t, o)
	deletes := emulator.Calls("DeleteStack")
	if len(deletes) != 1 || deletes[0].Form.Get("StackName") != first.Active.StackName ||
		deletes[0].AccessKey != assumedKey(conn.Active.RoleARN) {
		t.Fatalf("DeleteStack calls %v, want the first generation's stack deleted through the new role", deletes)
	}
	due(t, o, conn)
	advance(t, o)
	if conn := current(t, o, alice); conn == nil || conn.Phase != compute.ConnReady || conn.Retiring != nil || conn.Active.Generation != 2 {
		t.Fatalf("after the old stack is gone: %+v, want ready on the second generation", conn)
	}
	if roleDeletedBy(emulator, first.Active.RoleARN) != assumedKey(conn.Active.RoleARN) || customer.hasRole(first.Active.RoleARN) {
		t.Fatalf("DeleteRole calls %v, want the first generation's role deleted through the new role", emulator.Calls("DeleteRole"))
	}

	again, err := o.compute.Reconnect(ctx, alice, "")
	if err != nil {
		t.Fatal(err)
	}
	customer.authorize(t, o, again, role{})
	cancelled, err := o.compute.CancelReconnect(ctx, alice)
	if err != nil || !cancelled.HostsWorkloads() {
		t.Fatalf("cancel reconnect: %+v %v, want the account still hosting", cancelled, err)
	}
	for n := 0; n < 5 && phaseOf(t, o, alice) != compute.ConnReady; n++ {
		due(t, o, conn)
		advance(t, o)
	}
	kept := current(t, o, alice)
	if kept == nil || kept.Phase != compute.ConnReady || kept.Active.Generation != 2 || kept.Pending != nil || kept.Retiring != nil {
		t.Fatalf("after cancelling a reconnect: %+v, want ready on the second generation", kept)
	}
	deletes = emulator.Calls("DeleteStack")
	if len(deletes) != 2 || deletes[1].Form.Get("StackName") != again.Pending.StackName ||
		deletes[1].AccessKey != assumedKey(kept.Active.RoleARN) {
		t.Fatalf("DeleteStack calls %v, want the cancelled replacement's stack deleted through the active role", deletes)
	}
	if roleDeletedBy(emulator, again.Pending.RoleARN) != assumedKey(kept.Active.RoleARN) || customer.hasRole(again.Pending.RoleARN) {
		t.Fatalf("DeleteRole calls %v, want the cancelled replacement's role deleted through the active role", emulator.Calls("DeleteRole"))
	}
}

// roleDeletedBy returns the access key of the DeleteRole call on the role.
func roleDeletedBy(e *ec2fake.Emulator, arn string) string {
	for _, c := range e.Calls("DeleteRole") {
		if c.Form.Get("RoleName") == roleNameOf(arn) {
			return c.AccessKey
		}
	}
	return ""
}

// removeUnattended advances the account's disconnect until the connection
// is gone, failing on any step left to the customer.
func removeUnattended(t *testing.T, o owners, account identity.UserID, conn compute.Connection) {
	t.Helper()
	for n := 0; n < 15 && phaseOf(t, o, account) != ""; n++ {
		if c := current(t, o, account); c.Phase == compute.ConnActionRequire {
			t.Fatalf("the removal stopped for the customer: %+v", c.Customer)
		}
		due(t, o, conn)
		advance(t, o)
	}
	if phase := phaseOf(t, o, account); phase != "" {
		t.Fatalf("the connection is %s, want removed", phase)
	}
}

func advanceUntilRemoved(t *testing.T, o owners, account identity.UserID, conn compute.Connection) {
	t.Helper()
	for n := 0; n < 5 && phaseOf(t, o, account) != ""; n++ {
		due(t, o, conn)
		advance(t, o)
	}
	if c := current(t, o, account); c != nil {
		t.Fatalf("the connection is %s (%+v), want removed", c.Phase, c.Customer)
	}
}

func customerURL(c *compute.Connection) string {
	if c.Customer == nil {
		return ""
	}
	return c.Customer.URL
}

func phaseOf(t *testing.T, o owners, account identity.UserID) compute.ConnectionPhase {
	t.Helper()
	if conn := current(t, o, account); conn != nil {
		return conn.Phase
	}
	return ""
}

func deletedStacks(e *ec2fake.Emulator) []string {
	var out []string
	for _, c := range e.Calls("DeleteStack") {
		out = append(out, c.Form.Get("StackName"))
	}
	return out
}

func imagedConnectionFleet(t *testing.T) (owners, *ec2fake.Emulator, *customerAWS) {
	t.Helper()
	emulator := ec2fake.NewEmulator(t)
	o := newOwners(t, fleetConfig(emulatorFleet(emulator, compute.Fleet{
		PrincipalARN: platformPrincipal, Images: &compute.NodeImages{CPU: map[string]string{"us-east-2": "ami-0baked"}},
	})))
	emulator.On("ModifyImageAttribute", func(ec2fake.Call) ec2fake.Reply { return modifyImageAttributeReply() })
	emulator.On("DescribeImages", func(call ec2fake.Call) ec2fake.Reply {
		if call.Form.Get("Owner.1") != "self" || call.Form.Get("ExecutableBy.1") != "111111111111" ||
			!strings.Contains(call.Header.Get("Authorization"), "/us-east-2/") {
			return describeImagesReply()
		}
		return describeImagesReply("ami-0baked", "ami-0older")
	})
	return o, emulator, newCustomerAWS(emulator)
}

func unshared(e *ec2fake.Emulator) bool {
	var removed []string
	for _, c := range e.Calls("ModifyImageAttribute") {
		if c.AccessKey == platformAccessKey && c.Form.Get("LaunchPermission.Remove.1.UserId") == "111111111111" {
			removed = append(removed, c.Form.Get("ImageId"))
		}
	}
	slices.Sort(removed)
	return slices.Equal(removed, []string{"ami-0baked", "ami-0older"})
}

func TestDisconnectDrainsInstancesThenRemovesTheStack(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	o, emulator, customer := imagedConnectionFleet(t)
	alice := newUser(t, o.pool, "alice@example.com")
	conn := connected(t, o, customer, alice)
	dbtest.Exec(t, o.pool, "delete from fleet_networks where owner = $1", conn.ID.String())
	if err := o.compute.EnsureNetworks(ctx, discard()); err != nil {
		t.Fatal(err)
	}
	if creates := emulator.Calls("CreateVpc"); len(creates) != 1 || creates[0].AccessKey != assumedKey(conn.Active.RoleARN) {
		t.Fatalf("CreateVpc calls %v, want the account's network made through its role", creates)
	}
	ws := newWorkspace(t, o.pool, "prod", alice)
	dbtest.Exec(t, o.pool, "update workspaces set connection_id = $1 where id = $2", conn.ID, ws)
	if _, err := o.compute.Disconnect(ctx, alice); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("disconnect with a workspace in the account: %v, want Conflict", err)
	}
	dbtest.Exec(t, o.pool, "update workspaces set connection_id = null where id = $1", ws)
	dbtest.Exec(t, o.pool, `insert into capacity_cooldowns (connection_key, region, instance_type, market, until, reason)
values ($1::text, 'us-east-2', 'm7i.large', 'spot', now() + interval '1 hour', 'refused')`, conn.ID)
	dbtest.Exec(t, o.pool, `insert into fleet_markets (market, plan, generated_at, expires_at)
values ($1::text || '/spot', '{}', now(), now() + interval '1 hour')`, conn.ID)

	host := compute.NewTestHost(t, o.pool, compute.TestHost{Kind: compute.KindConnection, Provider: compute.ProviderAWS, Market: compute.MarketSpot,
		Region: "us-east-2", InstanceID: "i-0000000000000c001"})
	dbtest.Exec(t, o.pool, "update hosts set connection_id = $1 where id = $2", conn.ID, uuid.UUID(host))
	var ended atomic.Bool
	emulator.On("TerminateInstances", func(call ec2fake.Call) ec2fake.Reply {
		ended.Store(true)
		return terminateInstancesReply(call)
	})
	emulator.On("DescribeInstances", func(call ec2fake.Call) ec2fake.Reply {
		if ended.Load() || !strings.Contains(call.Header.Get("Authorization"), "/us-east-2/") {
			return ec2fake.DescribeInstancesReply()
		}
		return ec2fake.DescribeInstancesReply(ec2fake.ListedInstance{ID: "i-0000000000000c001", State: "running",
			Tags: map[string]string{"lazycloud:fleet": "lazycloud-test", "lazycloud:host-id": uuid.UUID(host).String()}})
	})

	stopped := compute.NewTestHost(t, o.pool, compute.TestHost{Kind: compute.KindConnection, Provider: compute.ProviderAWS, Phase: compute.PhaseStopped,
		Region: "us-east-2", InstanceID: "i-0000000000000c002"})
	dbtest.Exec(t, o.pool, "update hosts set connection_id = $1 where id = $2", conn.ID, uuid.UUID(stopped))
	draining, err := o.compute.Disconnect(ctx, alice)
	if err != nil || draining == nil || draining.Phase != compute.ConnDraining {
		t.Fatalf("disconnect: %+v %v, want disconnect_draining", draining, err)
	}
	advance(t, o)
	if phase := phaseOf(t, o, alice); phase != compute.ConnDraining {
		t.Fatalf("with an instance left the connection is %s, want still draining", phase)
	}
	if err := o.compute.Retire(ctx, discard()); err != nil {
		t.Fatal(err)
	}
	if phase, _ := hostPhase(t, o.pool, stopped); phase != string(compute.PhaseTerminating) {
		t.Fatalf("the account's stopped reserve is %s, want terminating", phase)
	}
	dbtest.Exec(t, o.pool, "update hosts set phase = 'deleted' where id = $1", uuid.UUID(stopped))
	actuate(t, o)
	terms := emulator.Calls("TerminateInstances")
	if len(terms) != 1 || terms[0].AccessKey != assumedKey(conn.Active.RoleARN) {
		t.Fatalf("TerminateInstances calls %v, want the account's instance terminated through its role", terms)
	}
	if err := o.compute.Reconcile(ctx, discard()); err != nil {
		t.Fatal(err)
	}
	if phase, _ := hostPhase(t, o.pool, host); phase != string(compute.PhaseDeleted) {
		t.Fatalf("terminated connection host is %s, want deleted", phase)
	}
	describe := emulator.Handler("DescribeStacks")
	var unanswered atomic.Bool
	emulator.On("DescribeStacks", func(ec2fake.Call) ec2fake.Reply {
		unanswered.Store(true)
		return dropped()
	})
	due(t, o, conn)
	advance(t, o)
	if !unanswered.Load() {
		t.Fatal("the removal did not read the stack")
	}
	if n := dbtest.One[int](t, o.pool, "select count(*)::int from cloud_authorizations where id = $1 and stack_deleted_at is null", conn.Active.ID); n != 1 || phaseOf(t, o, alice) == "" {
		t.Fatal("a stack read without an answer was recorded as the stack deleted")
	}
	emulator.On("DescribeStacks", describe)
	due(t, o, conn)
	advance(t, o)
	if phase := phaseOf(t, o, alice); phase != compute.ConnVerifying {
		t.Fatalf("without instances, after DeleteStack the connection is %s, want verifying_revocation", phase)
	}
	if deletes := deletedStacks(emulator); len(deletes) != 1 || deletes[0] != conn.Active.StackName {
		t.Fatalf("DeleteStack calls %v, want the active stack", deletes)
	}
	assumed := len(emulator.Calls("AssumeRole"))
	if err := o.compute.Reconcile(ctx, discard()); err != nil {
		t.Fatal(err)
	}
	for _, c := range emulator.Calls("AssumeRole")[assumed:] {
		if c.Form.Get("RoleArn") == conn.Active.RoleARN {
			t.Fatal("reconcile assumed the role the removal is deleting")
		}
	}
	due(t, o, conn)
	advance(t, o)
	if phase := phaseOf(t, o, alice); phase != "" {
		t.Fatalf("after the stack was deleted the connection is %s, want deleted", phase)
	}
	customer.mu.Lock()
	status := customer.stacks[conn.Active.StackName].Status
	customer.mu.Unlock()
	if status != "DELETE_COMPLETE" || customer.hasRole(conn.Active.RoleARN) {
		t.Fatalf("stack %s and the connection role kept %t, want the stack deleted and no role left", status, customer.hasRole(conn.Active.RoleARN))
	}
	if deletes := emulator.Calls("DeleteRole"); len(deletes) != 1 || deletes[0].AccessKey != assumedKey(conn.Active.RoleARN) {
		t.Fatalf("DeleteRole calls %v, want the role deleting itself", deletes)
	}
	if !unshared(emulator) {
		t.Fatalf("ModifyImageAttribute calls %v, want the platform removing 111111111111's launch permission on ami-0baked",
			emulator.Calls("ModifyImageAttribute"))
	}
	if n := dbtest.One[int](t, o.pool, `select (select count(*) from capacity_cooldowns where connection_key = $1::text) +
(select count(*) from fleet_markets where starts_with(market, $1::text)) +
(select count(*) from fleet_networks where owner = $1::text)`, conn.ID); n != 0 {
		t.Fatalf("%d cooldown, market and network rows of the removed connection remain", n)
	}
	customer.vpcs.with(func() {
		if len(customer.vpcs.vpcs) != 0 {
			t.Fatalf("VPCs %v remain in the removed account", customer.vpcs.vpcs)
		}
	})

	t.Run("a role IAM strips before it deletes itself keeps the removal until the role is gone", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		o, _, customer := connectionFleet(t)
		customer.immediate = true
		alice := newUser(t, o.pool, "alice@example.com")
		conn := connected(t, o, customer, alice)

		if _, err := o.compute.Disconnect(ctx, alice); err != nil {
			t.Fatal(err)
		}
		for n := 0; n < 15 && phaseOf(t, o, alice) != compute.ConnActionRequire && phaseOf(t, o, alice) != ""; n++ {
			due(t, o, conn)
			advance(t, o)
		}
		stuck := current(t, o, alice)
		if stuck == nil || stuck.Phase != compute.ConnActionRequire || !strings.Contains(customerURL(stuck), "/iam/home#/roles/details/"+roleNameOf(conn.Active.RoleARN)) {
			t.Fatalf("with the role %s left (%t): %+v, want action_required linking the role", conn.Active.RoleARN, customer.hasRole(conn.Active.RoleARN), stuck)
		}
		customer.deleteRole(conn.Active.RoleARN)
		advanceUntilRemoved(t, o, alice, conn)
	})
	t.Run("a removal goes on after the role's compute policy went without an answer", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		o, emulator, customer := connectionFleet(t)
		alice := newUser(t, o.pool, "alice@example.com")
		conn := connected(t, o, customer, alice)
		customer.deleteStack(conn.Active.StackName)
		deletePolicy := emulator.Handler("DeleteRolePolicy")
		var answered atomic.Bool
		emulator.On("DeleteRolePolicy", func(call ec2fake.Call) ec2fake.Reply {
			reply := deletePolicy(call)
			if call.Form.Get("PolicyName") == "lazycloud-compute" && !answered.Swap(true) {
				return dropped()
			}
			return reply
		})

		if _, err := o.compute.Disconnect(ctx, alice); err != nil {
			t.Fatal(err)
		}
		removeUnattended(t, o, alice, conn)
		if policies, kept := customer.policiesOf(conn.Active.RoleARN); kept && len(policies) != 0 || !answered.Load() {
			t.Fatalf("the role kept policies %v, want it gone or granting nothing", policies)
		}
	})
	t.Run("a stack from a template that deleted its role ends in a step for the customer", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		o, _, customer := connectionFleet(t)
		alice := newUser(t, o.pool, "alice@example.com")
		conn := connected(t, o, customer, alice)
		customer.fromOldTemplate(t, o, conn)

		if _, err := o.compute.Disconnect(ctx, alice); err != nil {
			t.Fatal(err)
		}
		for n := 0; n < 15 && phaseOf(t, o, alice) != compute.ConnActionRequire; n++ {
			due(t, o, conn)
			advance(t, o)
		}
		stuck := current(t, o, alice)
		if stuck == nil || stuck.Phase != compute.ConnActionRequire || !strings.Contains(customerURL(stuck), url.QueryEscape(conn.Active.StackID)) {
			t.Fatalf("after AWS could not finish deleting the stack through its own role: %+v, want action_required linking the stack", stuck)
		}
		customer.finishFailedDeletes()
		if _, err := o.compute.Retry(ctx, alice); err != nil {
			t.Fatal(err)
		}
		advance(t, o)
		advance(t, o)
		if phase := phaseOf(t, o, alice); phase != "" {
			t.Fatalf("after the customer deleted the stack the connection is %s, want deleted", phase)
		}
	})
	t.Run("mid-reconnect deletes both generations' stacks", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		o, emulator, customer := connectionFleet(t)
		alice := newUser(t, o.pool, "alice@example.com")
		first := connected(t, o, customer, alice)
		reconnecting, err := o.compute.Reconnect(ctx, alice, "")
		if err != nil {
			t.Fatal(err)
		}
		customer.authorize(t, o, reconnecting, role{})

		if _, err := o.compute.Disconnect(ctx, alice); err != nil {
			t.Fatal(err)
		}
		removeAll(t, o, customer, alice, first)
		deletes := emulator.Calls("DeleteStack")
		if got := deletedStacks(emulator); !slices.Equal(got, []string{reconnecting.Pending.StackName, first.Active.StackName}) {
			t.Fatalf("DeleteStack calls %v, want the replacement's stack, then the active one", got)
		}
		for _, d := range deletes {
			if d.AccessKey != assumedKey(first.Active.RoleARN) {
				t.Errorf("DeleteStack %s through %s, want the active role", d.Form.Get("StackName"), d.AccessKey)
			}
		}
	})
	t.Run("an unfinished setup goes with the stack the customer creates", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		o, emulator, customer := connectionFleet(t)
		bob, carol := newUser(t, o.pool, "bob@example.com"), newUser(t, o.pool, "carol@example.com")
		connect(t, o, bob, "222222222222")
		creating := connect(t, o, carol, "333333333333")
		for _, account := range []identity.UserID{bob, carol} {
			if conn, err := o.compute.Disconnect(ctx, account); err != nil || conn == nil || conn.Phase != compute.ConnRevoking {
				t.Fatalf("disconnect an unfinished setup: %+v %v, want revoking", conn, err)
			}
		}
		customer.authorize(t, o, creating, role{})
		advance(t, o)
		if phase := phaseOf(t, o, bob); phase != "" {
			t.Fatalf("connection %q with no stack in AWS, want removed", phase)
		}
		removeAll(t, o, customer, carol, creating)
		if got := deletedStacks(emulator); !slices.Equal(got, []string{creating.Pending.StackName}) {
			t.Fatalf("DeleteStack calls %v, want only the stack the customer created", got)
		}
	})
	t.Run("a stack the customer already deleted", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		o, emulator, customer := imagedConnectionFleet(t)
		alice := newUser(t, o.pool, "alice@example.com")
		conn := connected(t, o, customer, alice)
		customer.deleteStack(conn.Active.StackName)

		if _, err := o.compute.Disconnect(ctx, alice); err != nil {
			t.Fatal(err)
		}
		advance(t, o)
		if phase := phaseOf(t, o, alice); phase != "" || len(emulator.Calls("DeleteStack")) != 0 || !unshared(emulator) {
			t.Fatalf("connection %q with %d DeleteStack calls and image calls %v, want it removed with the launch permission",
				phase, len(emulator.Calls("DeleteStack")), emulator.Calls("ModifyImageAttribute"))
		}
		if customer.hasRole(conn.Active.RoleARN) {
			t.Fatal("the role the deleted stack retained is left")
		}
	})
}

func TestRemovingOneOfTwoConnectionsToAnAccountKeepsItsNetworks(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	o, _, customer := connectionFleet(t)
	alice, bob := newUser(t, o.pool, "alice@example.com"), newUser(t, o.pool, "bob@example.com")
	gone := connected(t, o, customer, alice)
	connected(t, o, customer, bob)
	dbtest.Exec(t, o.pool, "delete from fleet_networks where owner <> 'platform'")
	if err := o.compute.EnsureNetworks(ctx, discard()); err != nil {
		t.Fatal(err)
	}
	if _, err := o.compute.Disconnect(ctx, alice); err != nil {
		t.Fatal(err)
	}
	removeAll(t, o, customer, alice, gone)
	customer.vpcs.with(func() {
		if len(customer.vpcs.vpcs) != 1 {
			t.Fatalf("VPCs %v, want the account's network kept for bob's connection", customer.vpcs.vpcs)
		}
	})
}

func TestARevokedRoleDuringTheDrainEndsInForget(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	o, emulator, customer := imagedConnectionFleet(t)
	alice := newUser(t, o.pool, "alice@example.com")
	conn := connected(t, o, customer, alice)
	host := compute.NewTestHost(t, o.pool, compute.TestHost{Kind: compute.KindConnection, Provider: compute.ProviderAWS, Market: compute.MarketSpot,
		Region: "us-east-2", InstanceID: "i-0000000000000d001"})
	dbtest.Exec(t, o.pool, "update hosts set connection_id = $1 where id = $2", conn.ID, uuid.UUID(host))
	customer.deleteRole(conn.Active.RoleARN)

	if _, err := o.compute.Disconnect(ctx, alice); err != nil {
		t.Fatal(err)
	}
	if _, err := o.compute.Forget(ctx, alice); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("forget while draining: %v, want Conflict", err)
	}
	if err := o.compute.Retire(ctx, discard()); err != nil {
		t.Fatal(err)
	}
	advance(t, o)
	stuck := current(t, o, alice)
	if stuck == nil || stuck.Phase != compute.ConnActionRequire || !strings.Contains(customerURL(stuck), "console.aws.amazon.com/ec2") ||
		!slices.Equal(stuck.Actions(), []compute.ConnectionAction{compute.ActionRetry, compute.ActionForget}) {
		t.Fatalf("with the role gone mid-drain: %+v, want action_required showing the instances, with retry and forget", stuck)
	}

	left, err := o.compute.Forget(ctx, alice)
	if err != nil {
		t.Fatal(err)
	}
	want := map[compute.LeftoverKind]string{compute.LeftoverStack: conn.Active.StackID, compute.LeftoverInstance: "i-0000000000000d001"}
	if len(left) != 2 {
		t.Fatalf("left in AWS %+v, want the stack and the instance", left)
	}
	for _, l := range left {
		if want[l.Kind] != l.ID || l.Region != "us-east-2" || !strings.Contains(l.ConsoleURL, "console.aws.amazon.com") {
			t.Errorf("leftover %+v, want %s %s in us-east-2 with a console link", l, l.Kind, want[l.Kind])
		}
	}
	if phase := phaseOf(t, o, alice); phase != "" || !unshared(emulator) {
		t.Fatalf("after forget the connection is %q with ModifyImageAttribute calls %v, want it deleted and the launch permission removed",
			phase, emulator.Calls("ModifyImageAttribute"))
	}
	if phase, _ := hostPhase(t, o.pool, host); phase != string(compute.PhaseFailed) {
		t.Fatalf("the forgotten connection's host is %s, want failed", phase)
	}
	if enrolled := dbtest.One[bool](t, o.pool, "select token_hash is not null from hosts where id = $1", uuid.UUID(host)); enrolled {
		t.Fatal("the forgotten connection's host keeps its agent token")
	}

	t.Run("a stack AWS fails to delete shows why and goes once the cause is cleared", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		o, _, customer := connectionFleet(t)
		alice := newUser(t, o.pool, "alice@example.com")
		conn := connected(t, o, customer, alice)
		customer.mu.Lock()
		customer.failDelete[conn.Active.StackName] = true
		customer.mu.Unlock()

		if _, err := o.compute.Disconnect(ctx, alice); err != nil {
			t.Fatal(err)
		}
		for n := 0; n < 15 && phaseOf(t, o, alice) != compute.ConnActionRequire; n++ {
			due(t, o, conn)
			advance(t, o)
		}
		stuck := current(t, o, alice)
		if stuck == nil || stuck.Phase != compute.ConnActionRequire || !strings.Contains(customerURL(stuck), "console.aws.amazon.com/cloudformation") ||
			!strings.Contains(stuck.Customer.Label, "failed to delete: [NodeRole]") {
			t.Fatalf("after DELETE_FAILED: %+v, want action_required with the stack's console URL and why AWS failed", stuck)
		}
		customer.mu.Lock()
		customer.failDelete[conn.Active.StackName] = false
		customer.mu.Unlock()
		advanceUntilRemoved(t, o, alice, conn)
	})
	t.Run("instances that outlast the drain bound", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		emulator := ec2fake.NewEmulator(t)
		o := newOwners(t, fleetConfig(emulatorFleet(emulator, compute.Fleet{
			PrincipalARN: platformPrincipal, BucketPrefix: "lazycloud-ws-test", DrainWait: time.Nanosecond,
		})))
		customer := newCustomerAWS(emulator)
		alice := newUser(t, o.pool, "alice@example.com")
		conn := connected(t, o, customer, alice)
		host := compute.NewTestHost(t, o.pool, compute.TestHost{Kind: compute.KindConnection, Provider: compute.ProviderAWS, Market: compute.MarketSpot,
			Region: "us-east-2", InstanceID: "i-0000000000000e001"})
		dbtest.Exec(t, o.pool, "update hosts set connection_id = $1 where id = $2", conn.ID, uuid.UUID(host))
		if _, err := o.compute.Disconnect(ctx, alice); err != nil {
			t.Fatal(err)
		}
		advance(t, o)
		if stuck := current(t, o, alice); stuck == nil || stuck.Phase != compute.ConnActionRequire || !strings.Contains(customerURL(stuck), "console.aws.amazon.com/ec2") {
			t.Fatalf("past the drain bound: %+v, want action_required showing the instances", stuck)
		}
	})
}

func TestConcurrentPassesRunEachConnectionStepOnce(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	o, emulator, customer := connectionFleet(t)
	alice, bob := newUser(t, o.pool, "alice@example.com"), newUser(t, o.pool, "bob@example.com")
	customer.authorize(t, o, connect(t, o, alice, "111111111111"), role{})
	validate(t, o, alice)
	customer.authorize(t, o, connect(t, o, bob, "222222222222"), role{})
	validate(t, o, bob)
	for _, account := range []identity.UserID{alice, bob} {
		if _, err := o.compute.Disconnect(ctx, account); err != nil {
			t.Fatal(err)
		}
	}

	entered, release := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	var read []string
	emulator.On("DescribeStacks", func(call ec2fake.Call) ec2fake.Reply {
		mu.Lock()
		read = append(read, call.Form.Get("StackName"))
		first := len(read) == 1
		mu.Unlock()
		if first {
			close(entered)
			<-release
		}
		return ec2fake.QueryError(http.StatusBadRequest, "ValidationError", "Stack with id "+call.Form.Get("StackName")+" does not exist")
	})
	done := make(chan error, 1)
	go func() {
		_, err := o.compute.AdvanceConnections(ctx, discard())
		done <- err
	}()
	<-entered
	second, err := o.compute.AdvanceConnections(ctx, discard())
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if err != nil || second != 1 || len(read) != 2 || read[0] == read[1] {
		t.Fatalf("the second pass ran %d steps (%v) and the stacks read were %v, want it to run the other connection's step once",
			second, err, read)
	}
}

func TestALaunchRacingADisconnectDoesNotLaunch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	emulator := ec2fake.NewEmulator(t)
	o := newOwners(t, fleetConfig(emulatorFleet(emulator, compute.Fleet{PrincipalARN: platformPrincipal})))
	publish(t, o.compute)
	customer := newCustomerAWS(emulator)
	emulator.On("RunInstances", launched(t))
	alice := newUser(t, o.pool, "alice@example.com")
	conn := connected(t, o, customer, alice)
	nodeRole := dbtest.One[string](t, o.pool, "select node_role_arn from cloud_authorizations where connection_id = $1", conn.ID)
	dbtest.Exec(t, o.pool, "update cloud_authorizations set node_role_arn = null where connection_id = $1", conn.ID)
	roleless := compute.NewTestHost(t, o.pool, compute.TestHost{Kind: compute.KindConnection, Provider: compute.ProviderAWS, Phase: compute.PhaseRequested,
		Market: compute.MarketSpot, Region: "us-east-2", Zone: "us-east-2a", ZoneID: "use2-az1", Unenrolled: true})
	dbtest.Exec(t, o.pool, "update hosts set connection_id = $1, instance_type = 'm7i.large' where id = $2", conn.ID, uuid.UUID(roleless))
	launch(t, o)
	if phase, _ := hostPhase(t, o.pool, roleless); phase != string(compute.PhaseFailed) || len(emulator.Calls("RunInstances")) != 0 {
		t.Fatalf("host of a connection without a node role is %s after %d RunInstances calls, want failed and none", phase, len(emulator.Calls("RunInstances")))
	}
	dbtest.Exec(t, o.pool, "update cloud_authorizations set node_role_arn = $2 where connection_id = $1", conn.ID, nodeRole)
	host := compute.NewTestHost(t, o.pool, compute.TestHost{Kind: compute.KindConnection, Provider: compute.ProviderAWS, Phase: compute.PhaseRequested,
		Market: compute.MarketSpot, Region: "us-east-2", Zone: "us-east-2a", ZoneID: "use2-az1", Unenrolled: true})
	dbtest.Exec(t, o.pool, "update hosts set connection_id = $1, instance_type = 'm7i.large' where id = $2", conn.ID, uuid.UUID(host))

	if _, err := o.compute.Disconnect(ctx, alice); err != nil {
		t.Fatal(err)
	}
	if n := launch(t, o); n != 0 || len(emulator.Calls("RunInstances")) != 0 {
		t.Fatalf("launched %d with %d RunInstances calls into a disconnecting account", n, len(emulator.Calls("RunInstances")))
	}
	advance(t, o)
	if phase := phaseOf(t, o, alice); phase == compute.ConnDraining {
		t.Fatal("the drain still waits on the host that never launched")
	}
}

func TestAWorkspaceCreatedDuringADisconnectBlocksIt(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	o, _, customer := connectionFleet(t)
	alice := newUser(t, o.pool, "alice@example.com")
	connected(t, o, customer, alice)

	disconnected := make(chan error, 1)
	place := func(ctx context.Context, tx pgx.Tx) (uuid.UUID, error) {
		id, err := o.compute.PlaceWorkspace(ctx, tx, alice)
		if err != nil {
			return id, err
		}
		go func() {
			_, err := o.compute.Disconnect(ctx, alice)
			disconnected <- err
		}()
		dbtest.WaitForLockWaits(t, o.pool, 1) //nolint:contextcheck // ctx is t.Context().
		return id, nil
	}
	admin := identity.Principal{User: alice, IsAdmin: true}
	if _, err := identity.NewIdentity(o.pool, identity.Config{}).CreateOwnedWorkspace(ctx, admin, "prod", place); err != nil {
		t.Fatal(err)
	}
	if err := <-disconnected; apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("disconnect racing the workspace: %v, want Conflict", err)
	}
}

func TestAConnectionTakesWorkWhileItsRoleIsRevalidated(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	emulator := ec2fake.NewEmulator(t)
	o := newOwners(t, fleetConfig(emulatorFleet(emulator, compute.Fleet{PrincipalARN: platformPrincipal})))
	publish(t, o.compute)
	customer := newCustomerAWS(emulator)
	emulator.On("RunInstances", launched(t))
	alice := newUser(t, o.pool, "alice@example.com")
	conn := connected(t, o, customer, alice)

	identify := emulator.Handler("GetCallerIdentity")
	entered, release := make(chan struct{}), make(chan struct{})
	var enter, leave sync.Once
	defer leave.Do(func() { close(release) })
	emulator.On("GetCallerIdentity", func(call ec2fake.Call) ec2fake.Reply {
		enter.Do(func() {
			close(entered)
			<-release
		})
		return identify(call)
	})
	validated := make(chan error, 1)
	go func() {
		_, err := o.compute.Validate(ctx, alice)
		validated <- err
	}()
	<-entered
	if phase := phaseOf(t, o, alice); phase != compute.ConnValidating {
		t.Fatalf("while the check runs the connection is %s, want validating", phase)
	}
	host := compute.NewTestHost(t, o.pool, compute.TestHost{Kind: compute.KindConnection, Provider: compute.ProviderAWS, Phase: compute.PhaseRequested,
		Market: compute.MarketSpot, Region: "us-east-2", Zone: "us-east-2a", ZoneID: "use2-az1", Unenrolled: true})
	dbtest.Exec(t, o.pool, "update hosts set connection_id = $1, instance_type = 'm7i.large' where id = $2", conn.ID, uuid.UUID(host))
	if n := launch(t, o); n != 1 {
		t.Fatalf("launched %d while the role was revalidated, want 1", n)
	}
	tx, err := o.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, placed := o.compute.PlaceWorkspace(ctx, tx, alice)
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if placed != nil {
		t.Fatalf("place a workspace while the role was revalidated: %v", placed)
	}
	leave.Do(func() { close(release) })
	if err := <-validated; err != nil {
		t.Fatal(err)
	}

	t.Run("a retirement stuck on the customer takes none", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		o, _, customer := connectionFleet(t)
		alice := newUser(t, o.pool, "alice@example.com")
		connected(t, o, customer, alice)
		reconnecting, err := o.compute.Reconnect(ctx, alice, "")
		if err != nil {
			t.Fatal(err)
		}
		customer.authorize(t, o, reconnecting, role{})
		customer.deleteRole(validate(t, o, alice).Active.RoleARN)
		advance(t, o)
		stuck := current(t, o, alice)
		if stuck == nil || stuck.Phase != compute.ConnActionRequire || stuck.Retiring == nil || stuck.HostsWorkloads() {
			t.Fatalf("with the new role gone mid-retirement: %+v, want action_required taking no new work", stuck)
		}
		tx, err := o.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := o.compute.PlaceWorkspace(ctx, tx, alice); apitypes.CodeOf(err) != apitypes.Conflict {
			t.Fatalf("place a workspace: %v, want Conflict", err)
		}
	})
}

func TestAReadyConnectionAWSRefusesTurnsDegradedOnItsOwn(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	o, _, customer := connectionFleet(t)
	alice := newUser(t, o.pool, "alice@example.com")
	conn := connected(t, o, customer, alice)

	customer.stripPolicy(conn.Active.RoleARN)
	if err := o.compute.Reconcile(ctx, discard()); err != nil {
		t.Fatal(err)
	}
	advance(t, o)
	degraded := current(t, o, alice)
	if degraded == nil || degraded.Phase != compute.ConnDegraded || degraded.HostsWorkloads() ||
		code(degraded.Active) != compute.ErrPermissionDrift || !strings.Contains(degraded.Detail(), "AWS refused") {
		t.Fatalf("after AWS refused the fleet the connection's role: %+v, want degraded naming what AWS refused", degraded)
	}

	customer.restorePolicy(conn.Active.RoleARN)
	due(t, o, conn)
	advance(t, o)
	if phase := phaseOf(t, o, alice); phase != compute.ConnReady {
		t.Fatalf("with the role's policy back the connection is %s, want ready", phase)
	}
}
