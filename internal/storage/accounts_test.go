package storage_test

import (
	"cmp"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/identity"
	. "github.com/AmbientWare/lazycloud/internal/storage"
	"github.com/AmbientWare/lazycloud/internal/storage/storagetest"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

const customerAccount = "222222222222"

type assumed struct {
	role, session, externalID, policy string
}

// connectedStorage is a storage owner whose connected account is a key of
// the test Garage, reached through an STS stand-in that hands out that key
// for the connection's role. The stand-in answers with the AssumeRole
// response and the AccessDenied error body of the AWS STS API reference.
// Each session carries its role in its token, and S3 refuses a session of
// a role that is no longer the connection's, as AWS does once the role is
// deleted.
type connectedStorage struct {
	t          *testing.T
	pool       *pgxpool.Pool
	cfg        Config
	storage    *Storage
	compute    *compute.Compute
	account    storagetest.Account
	user       identity.UserID
	connection uuid.UUID
	role       string
	externalID string

	s3 *httptest.Server

	mu          sync.Mutex
	calls       []assumed
	roleDeleted bool
	// unowned counts requests to s3 that named no expected bucket owner,
	// other than CreateBucket, which takes none; owners counts the ones
	// that did, by owner.
	unowned int
	owners  map[string]int
}

func newConnectedStorage(t *testing.T) *connectedStorage {
	t.Helper()
	c := &connectedStorage{t: t, pool: dbtest.New(t), account: storagetest.ConnectedAccount(t)}
	sts := httptest.NewServer(http.HandlerFunc(c.assumeRole))
	t.Cleanup(sts.Close)
	c.cfg = withLinks(t, func() *Storage { return c.storage })
	garage, err := url.Parse(c.cfg.Endpoint)
	if err != nil {
		t.Fatal(err)
	}
	c.owners = map[string]int{}
	proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
		r.SetURL(garage)
		r.Out.Host = r.In.Host
		owner := cmp.Or(r.In.Header.Get("X-Amz-Expected-Bucket-Owner"), r.In.URL.Query().Get("x-amz-expected-bucket-owner"))
		c.mu.Lock()
		defer c.mu.Unlock()
		switch {
		case owner != "":
			c.owners[owner]++
		case r.In.Method != http.MethodPut || r.In.URL.RawQuery != "" || strings.Count(strings.Trim(r.In.URL.Path, "/"), "/") > 0:
			c.unowned++
		}
	}}
	c.s3 = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		current := sessionToken(c.role)
		c.mu.Unlock()
		if token := r.Header.Get("X-Amz-Security-Token"); token != "" && token != current {
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprint(w, `<Error><Code>InvalidToken</Code><Message>The provided token is malformed or otherwise invalid.</Message></Error>`)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(c.s3.Close)
	c.compute = compute.NewCompute(c.pool, nil, compute.Config{Fleet: compute.Fleet{
		AWS:       aws.Config{Region: "us-east-2", Credentials: credentials.NewStaticCredentialsProvider("AKIAPLATFORM0000TEST", "platform-secret", "")},
		Endpoints: compute.Endpoints{STS: sts.URL, S3: c.s3.URL},
	}})
	c.storage = NewStorage(c.pool, c.cfg, c.compute)

	user := dbtest.One[uuid.UUID](t, c.pool, `insert into users (email) values ('connected-' || gen_random_uuid() || '@example.test') returning id`)
	c.user = identity.UserID(user)
	c.connection = dbtest.One[uuid.UUID](t, c.pool, `insert into cloud_connections (account_id, aws_account_id, phase) values ($1, $2, 'ready') returning id`, user, customerAccount)
	c.role, c.externalID = "arn:aws:iam::"+customerAccount+":role/lazycloud-connection-g1", "external-"+uuid.NewString()
	if _, err := c.pool.Exec(t.Context(), `insert into cloud_authorizations
		(connection_id, generation, mode, slot, phase, role_arn, external_id, region)
		values ($1, 1, 'managed_stack', 'active', 'ready', $2, $3, $4)`, c.connection, c.role, c.externalID, c.account.Region); err != nil {
		t.Fatal(err)
	}
	return c
}

func (c *connectedStorage) workspace(connection *uuid.UUID) identity.WorkspaceID {
	c.t.Helper()
	id := dbtest.One[uuid.UUID](c.t, c.pool, `insert into workspaces (name, connection_id) values ('ws-' || substr(gen_random_uuid()::text, 1, 8), $1) returning id`, connection)
	dbtest.OwnWorkspaces(c.t, c.pool)
	return identity.WorkspaceID(id)
}

func (c *connectedStorage) assumeRole(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil || r.Form.Get("Action") != "AssumeRole" {
		http.Error(w, "only AssumeRole", http.StatusBadRequest)
		return
	}
	call := assumed{
		role: r.Form.Get("RoleArn"), session: r.Form.Get("RoleSessionName"),
		externalID: r.Form.Get("ExternalId"), policy: r.Form.Get("Policy"),
	}
	c.mu.Lock()
	c.calls = append(c.calls, call)
	deleted := c.roleDeleted
	c.mu.Unlock()
	if deleted || call.role != c.role || call.externalID != c.externalID {
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprint(w, `<ErrorResponse><Error><Type>Sender</Type><Code>AccessDenied</Code><Message>not authorized</Message></Error></ErrorResponse>`)
		return
	}
	var escaped strings.Builder
	_ = xml.EscapeText(&escaped, []byte(c.account.SecretAccessKey))
	_, _ = fmt.Fprintf(w, `<AssumeRoleResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><AssumeRoleResult>
<AssumedRoleUser><AssumedRoleId>AROAEXAMPLE:%[3]s</AssumedRoleId><Arn>arn:aws:sts::%[4]s:assumed-role/connection/%[3]s</Arn></AssumedRoleUser>
<Credentials><AccessKeyId>%[1]s</AccessKeyId><SecretAccessKey>%[2]s</SecretAccessKey><SessionToken>%[6]s</SessionToken><Expiration>%[5]s</Expiration></Credentials>
</AssumeRoleResult></AssumeRoleResponse>`, c.account.AccessKeyID, escaped.String(), call.session, customerAccount, time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		sessionToken(call.role))
}

func sessionToken(role string) string { return "session-of-" + role[strings.LastIndex(role, "/")+1:] }

func (c *connectedStorage) assumedCalls() []assumed {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]assumed(nil), c.calls...)
}

func (c *connectedStorage) accountClient() *s3.Client {
	return s3.New(s3.Options{
		Region: c.account.Region, BaseEndpoint: aws.String(c.cfg.Endpoint), UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider(c.account.AccessKeyID, c.account.SecretAccessKey, ""),
	})
}

func (c *connectedStorage) bucketRow(ws identity.WorkspaceID) (bucket, region string, connection *uuid.UUID) {
	c.t.Helper()
	if err := c.pool.QueryRow(c.t.Context(), `select b.bucket, b.region, w.connection_id from workspace_buckets b join workspaces w on w.id = b.workspace_id where b.workspace_id = $1`,
		uuid.UUID(ws)).Scan(&bucket, &region, &connection); err != nil {
		c.t.Fatal(err)
	}
	return bucket, region, connection
}

func (c *connectedStorage) deleteWorkspace(ws identity.WorkspaceID) {
	c.t.Helper()
	ctx := c.t.Context()
	if _, err := c.pool.Exec(ctx, `update workspaces set state = 'deleting', deletion_requested_at = now() where id = $1`, uuid.UUID(ws)); err != nil {
		c.t.Fatal(err)
	}
	for n := 0; ; n++ {
		progress, err := c.storage.DeleteWorkspaceStorage(ctx, slog.New(slog.DiscardHandler), ws)
		if err != nil {
			c.t.Fatalf("delete workspace storage: %v", err)
		}
		if progress == DeletionDone {
			break
		}
		if n == 5 {
			c.t.Fatal("workspace storage is still not empty")
		}
	}
	if removed, err := identity.NewIdentity(c.pool, identity.Config{}).FinishWorkspaceDeletion(ctx, ws); err != nil || !removed {
		c.t.Fatalf("remove workspace: removed %v err %v", removed, err)
	}
}

func hostPolicyReachesOnlyVolumesAndDisks(t *testing.T, policy, bucket string) {
	t.Helper()
	arn := "arn:aws:s3:::" + bucket
	for _, banned := range []string{`"s3:*"`, `"*"`, "DeleteBucket", "PutBucket", `"` + arn + `/*"`} {
		if strings.Contains(policy, banned) {
			t.Errorf("host policy holds %s: %s", banned, policy)
		}
	}
	var parsed struct {
		Statement []struct {
			Action    []string
			Resource  []string
			Condition struct {
				StringEquals map[string]string
				StringLike   map[string][]string
			}
		}
	}
	if err := json.Unmarshal([]byte(policy), &parsed); err != nil {
		t.Fatalf("host policy %q: %v", policy, err)
	}
	prefixes := map[string][]string{}
	for _, s := range parsed.Statement {
		if owner := s.Condition.StringEquals["s3:ResourceAccount"]; owner != customerAccount || len(s.Condition.StringEquals) != 1 {
			t.Errorf("%v holds on buckets owned by %q, want only %s's", s.Action, owner, customerAccount)
		}
		for _, action := range s.Action {
			prefixes[action] = s.Condition.StringLike["s3:prefix"]
			if !strings.HasPrefix(action, "s3:List") && !slices.Equal(s.Resource, []string{arn + "/volumes/*", arn + "/disks/*"}) {
				t.Errorf("%s reaches %v, want the bucket's volume and disk objects", action, s.Resource)
			}
		}
	}
	if got := prefixes["s3:ListBucket"]; !slices.Equal(got, []string{"volumes/*", "disks/*"}) {
		t.Errorf("ListBucket conditioned on prefixes %v, want volumes/ and disks/", got)
	}
	if got, ok := prefixes["s3:ListBucketMultipartUploads"]; !ok || got != nil {
		t.Errorf("ListBucketMultipartUploads granted %v on prefixes %v, want granted on none", ok, got)
	}
}

func TestConnectedWorkspaceKeepsItsStorageInItsAccount(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newConnectedStorage(t)
	ws := c.workspace(&c.connection)
	host := compute.HostID(uuid.New())

	grant, err := c.storage.HostGrant(ctx, host, ws)
	if err != nil {
		t.Fatalf("host grant: %v", err)
	}
	bucket, region, connection := c.bucketRow(ws)
	if want := c.cfg.Workspaces.Prefix + "-" + customerAccount + "-"; !strings.HasPrefix(bucket, want) || len(bucket) > 63 {
		t.Fatalf("bucket %q (%d characters), want %s<workspace> within 63", bucket, len(bucket), want)
	}
	if region != c.account.Region || connection == nil || *connection != c.connection {
		t.Fatalf("bucket recorded in %s for connection %v, want %s and %s", region, connection, c.account.Region, c.connection)
	}
	if grant.Bucket != bucket || grant.Region != region || grant.AccessKeyID != c.account.AccessKeyID {
		t.Fatalf("grant %s in %s with key %s, want the connection role's for %s in %s", grant.Bucket, grant.Region, grant.AccessKeyID, bucket, region)
	}
	if grant.Endpoint != c.s3.URL || !grant.PathStyle {
		t.Fatalf("grant at %s (path-style %v), want AWS S3 at %s, not the platform's store", grant.Endpoint, grant.PathStyle, c.s3.URL)
	}
	var hostCall bool
	for _, call := range c.assumedCalls() {
		if call.role != c.role || call.externalID != c.externalID {
			t.Errorf("assumed %s with external id %q, want the connection's role and external id", call.role, call.externalID)
		}
		if call.session == "lazycloud-host-"+host.String() {
			hostCall = true
			hostPolicyReachesOnlyVolumesAndDisks(t, call.policy, bucket)
		}
	}
	if !hostCall {
		t.Fatalf("no host session for %s among %+v", bucket, c.assumedCalls())
	}
	if _, err := storagetest.Client().ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(bucket)}); err == nil {
		t.Fatal("the platform's key reached the connected account's bucket")
	}

	if _, err := c.storage.CreateVolume(ctx, ws, "data"); err != nil {
		t.Fatal(err)
	}
	put, err := c.storage.PresignVolumeFile(ctx, ws, "data", apitypes.PresignVolumeFileRequest{Path: "notes.txt", Method: apitypes.PresignVolumeFileRequestMethodPut})
	if err != nil {
		t.Fatal(err)
	}
	if status, _ := send(t, put.Url, []byte("kept in the customer's account")); status != http.StatusOK {
		t.Fatalf("presigned upload: status %d", status)
	}
	read, err := c.storage.PresignVolumeFile(ctx, ws, "data", apitypes.PresignVolumeFileRequest{Path: "notes.txt", Method: apitypes.PresignVolumeFileRequestMethodGet})
	if err != nil {
		t.Fatal(err)
	}
	if status, body, _ := testkit.Get(t, read.Url, nil); status != http.StatusOK || string(body) != "kept in the customer's account" {
		t.Fatalf("download link: status %d body %q", status, body)
	}

	platformWorkspace := c.workspace(nil)
	platformHost := compute.HostID(dbtest.NewHost(t, c.pool, 1000, 1000))
	platformGrant, err := c.storage.HostGrant(ctx, platformHost, platformWorkspace)
	if err != nil {
		t.Fatalf("host grant of a platform workspace: %v", err)
	}
	platformBucket, platformRegion, connection := c.bucketRow(platformWorkspace)
	if want := c.cfg.Workspaces.Prefix + "-" + c.cfg.Workspaces.AccountID + "-"; !strings.HasPrefix(platformBucket, want) || len(platformBucket) > 63 {
		t.Fatalf("bucket %q, want %s<workspace> within 63 characters", platformBucket, want)
	}
	if platformRegion != c.cfg.Region || connection != nil || platformGrant.Bucket != platformBucket {
		t.Fatalf("bucket %s in %s for connection %v, grant for %s; want the platform's in %s", platformBucket, platformRegion, connection, platformGrant.Bucket, c.cfg.Region)
	}
	for _, call := range c.assumedCalls() {
		if call.session == "lazycloud-host-"+platformHost.String() {
			t.Fatalf("a platform workspace assumed %+v", call)
		}
	}
	hostClient := s3.New(s3.Options{
		Region: platformGrant.Region, BaseEndpoint: aws.String(platformGrant.Endpoint), UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider(platformGrant.AccessKeyID, platformGrant.SecretAccessKey, platformGrant.SessionToken),
	})
	if _, err := hostClient.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(platformBucket), Key: aws.String("volumes/x/file"), Body: strings.NewReader("x")}); err != nil {
		t.Fatal(err)
	}
	c.deleteWorkspace(platformWorkspace)
	if _, err := storagetest.Client().HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(platformBucket)}); err == nil {
		t.Fatal("the platform workspace's bucket outlived the workspace")
	}

	if _, err := c.compute.Disconnect(ctx, c.user); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("disconnect with a workspace's bucket in the account: %v, want a conflict", err)
	}
	c.deleteWorkspace(ws)
	if _, err := c.accountClient().HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(bucket)}); err == nil {
		t.Fatal("the workspace's bucket outlived the workspace")
	}
	if _, err := c.compute.Disconnect(ctx, c.user); err != nil {
		t.Fatalf("disconnect after the workspace went: %v", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.unowned != 0 || len(c.owners) != 1 || c.owners[customerAccount] == 0 {
		t.Fatalf("AWS S3 got %d requests naming no owner and %v by owner, want all naming %s", c.unowned, c.owners, customerAccount)
	}
}

func TestARevokedConnectionRefusesStorageAndKeepsItsBuckets(t *testing.T) {
	t.Parallel()
	c := newConnectedStorage(t)
	ctx := context.WithoutCancel(t.Context())
	fresh, used := c.workspace(&c.connection), c.workspace(&c.connection)
	if _, err := c.storage.HostGrant(ctx, compute.HostID(uuid.New()), used); err != nil {
		t.Fatal(err)
	}
	bucket, _, _ := c.bucketRow(used)
	if _, err := c.accountClient().PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String("volumes/x/kept"), Body: strings.NewReader("x")}); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.roleDeleted = true
	c.mu.Unlock()
	if _, err := c.compute.Validate(ctx, c.user); err != nil {
		t.Fatal(err)
	}
	for name, ws := range map[string]identity.WorkspaceID{"new": fresh, "existing": used} {
		if _, err := c.storage.HostGrant(ctx, compute.HostID(uuid.New()), ws); apitypes.CodeOf(err) != apitypes.Conflict {
			t.Errorf("grant on the %s bucket with the role deleted: %v, want a conflict", name, err)
		}
	}
	c.storage = NewStorage(c.pool, c.cfg, c.compute)
	c.deleteWorkspace(fresh)
	c.deleteWorkspace(used)
	if _, err := c.accountClient().HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String("volumes/x/kept")}); err != nil {
		t.Fatalf("the customer's data left their account: %v", err)
	}
	if _, err := c.compute.Disconnect(ctx, c.user); err != nil {
		t.Fatalf("disconnect after the workspaces went: %v", err)
	}
}

func TestStorageUsesTheRoleOfTheActiveAuthorizationAfterAReconnect(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := newConnectedStorage(t)
	ws := c.workspace(&c.connection)
	if _, err := c.storage.HostGrant(ctx, compute.HostID(uuid.New()), ws); err != nil {
		t.Fatal(err)
	}
	bucket, _, _ := c.bucketRow(ws)
	if _, err := c.accountClient().PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String("volumes/x/file"), Body: strings.NewReader("x")}); err != nil {
		t.Fatal(err)
	}
	signing := ConnectionCredentials(c.storage, c.connection)
	before, err := signing.Retrieve(ctx)
	if err != nil {
		t.Fatal(err)
	}
	replacement := "arn:aws:iam::" + customerAccount + ":role/lazycloud-connection-g2"
	dbtest.Exec(t, c.pool, "update cloud_authorizations set slot = null, phase = 'retired' where connection_id = $1", c.connection)
	dbtest.Exec(t, c.pool, `insert into cloud_authorizations (connection_id, generation, mode, slot, phase, role_arn, external_id, region)
		values ($1, 2, 'managed_stack', 'active', 'ready', $2, $3, $4)`, c.connection, replacement, c.externalID, c.account.Region)
	if within, err := signing.Retrieve(ctx); err != nil || within.SessionToken != before.SessionToken {
		t.Fatalf("within the recheck storage signs with %+v %v, want the role it read", within, err)
	}
	c.mu.Lock()
	c.role = replacement
	c.mu.Unlock()

	PassAccountRecheck(c.storage)
	c.deleteWorkspace(ws)
	if !slices.ContainsFunc(c.assumedCalls(), func(a assumed) bool { return a.session == "lazycloud-storage" && a.role == replacement }) {
		t.Fatalf("assumed %+v, want the storage session of the replacement role", c.assumedCalls())
	}
}
