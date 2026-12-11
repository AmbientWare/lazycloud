package api_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/control"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/databases"
	"github.com/AmbientWare/lazycloud/internal/databases/databasestest"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

const (
	databasesPath = "/v1/workspaces/acme/databases"
	tcpURL        = "tls://tcp.lazycloud.test:1995"
)

func (e *env) databaseOptions() apitypes.DatabaseOptions {
	e.t.Helper()
	var options apitypes.DatabaseOptions
	if status := e.do("GET", databasesPath+"/options", e.owner, nil, &options); status != 200 || len(options.Sizes) == 0 {
		e.t.Fatalf("database options: %d %+v", status, options)
	}
	return options
}

func (e *env) postgresRequest(name string) apitypes.CreateDatabaseRequest {
	return apitypes.CreateDatabaseRequest{Name: name, Engine: new(apitypes.Postgres), Size: e.databaseOptions().Sizes[0].Name}
}

func (e *env) createDatabase(req apitypes.CreateDatabaseRequest) apitypes.Database {
	e.t.Helper()
	var db apitypes.Database
	if status := e.do("POST", databasesPath, e.owner, req, &db); status != http.StatusCreated {
		e.t.Fatalf("create database %s: %d", req.Name, status)
	}
	return db
}

func (e *env) runEngine(db apitypes.Database) databasestest.Engine {
	e.t.Helper()
	owned := databases.Database{ID: databases.ID(db.Id), Workload: control.WorkloadID(db.WorkloadId)}
	if db.Volume != nil {
		owned.Volume = &databases.Volume{SizeGiB: db.Volume.SizeGib, TargetGiB: db.Volume.TargetGib}
	}
	return e.engines.Run(owned)
}

func (e *env) backUp(db apitypes.Database) apitypes.DatabaseBackup {
	e.t.Helper()
	var backup apitypes.DatabaseBackup
	if status := e.do("POST", databasesPath+"/"+db.Id.String()+"/backups", e.owner, nil, &backup); status != http.StatusCreated {
		e.t.Fatalf("back up %s: %d", db.Name, status)
	}
	return backup
}

func (e *env) connectAccount() {
	e.t.Helper()
	dbtest.Exec(e.t, e.pool, `
with conn as (insert into cloud_connections (account_id, aws_account_id, phase)
              select m.user_id, '123456789012', 'ready' from workspace_members m join workspaces w on w.id = m.workspace_id
              where w.name = 'acme' and m.role = 'owner' returning id)
update workspaces set connection_id = (select id from conn) where name = 'acme'`)
}

func (e *env) connectAccountWithoutVolumes() {
	e.t.Helper()
	e.connectAccount()
	dbtest.Exec(e.t, e.pool, `
insert into cloud_authorizations (connection_id, generation, mode, slot, phase, role_arn, external_id, region)
select id, 1, 'managed_stack', 'active', 'ready', 'arn:aws:iam::123456789012:role/lazycloud-connection-g1', 'external', 'us-east-2'
from cloud_connections`)
}

func TestDatabaseOptionsSayWhetherAndWhatAWorkspaceCanCreate(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		env     func(*testing.T) *env
		arrange func(*env)
		reason  apitypes.DatabaseUnavailableReason
		refusal apitypes.ErrorCode
	}{
		{name: "a server with a cloud fleet", env: newFleetEnv},
		{name: "a server with no cloud fleet", env: newEnv, reason: apitypes.DatabasesNoCloudFleet, refusal: apitypes.Unsupported},
		{
			name: "a cloud fleet with no node image for its database hosts", env: func(t *testing.T) *env {
				fleet := databasestest.ComputeFleet()
				fleet.Images = &compute.NodeImages{}
				return newEnvIn(t, &fleet)
			}, reason: apitypes.DatabasesNoCloudFleet, refusal: apitypes.Unsupported,
		},
		{
			name: "a connected account that cannot keep volumes", env: newFleetEnv,
			arrange: (*env).connectAccountWithoutVolumes, reason: apitypes.DatabasesAccountLacksVolumes, refusal: apitypes.Unsupported,
		},
		{
			name: "a connected account with no authorization", env: newFleetEnv,
			arrange: (*env).connectAccount, reason: apitypes.DatabasesAccountNotAuthorized, refusal: apitypes.Conflict,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e := c.env(t)
			if c.arrange != nil {
				c.arrange(e)
			}
			options := e.databaseOptions()
			v := options.Volume
			if len(options.Engines) == 0 || v.MinGib <= 0 || v.DefaultGib < v.MinGib || v.MaxGib < v.DefaultGib {
				t.Fatalf("options %+v, want engines and a volume range that holds its default", options)
			}
			for _, engine := range options.Engines {
				if engine.MajorVersion == 0 || engine.Port == 0 {
					t.Errorf("engine option %+v, want its version and port", engine)
				}
			}
			var refused apitypes.Error
			status := e.do("POST", databasesPath, e.owner, e.postgresRequest("orders"), &refused)
			if c.reason == "" {
				if !options.Available || options.UnavailableReason != nil || status != http.StatusCreated {
					t.Fatalf("options %+v and create %d, want databases available and the create accepted", options, status)
				}
				return
			}
			if options.Available || options.UnavailableReason == nil || *options.UnavailableReason != c.reason || options.UnavailableMessage == nil {
				t.Errorf("options %+v, want unavailable for %s with a message", options, c.reason)
			}
			if refused.Code != c.refusal || (c.refusal == apitypes.Unsupported && status != http.StatusBadRequest) {
				t.Errorf("create: %d %+v, want %s", status, refused, c.refusal)
			}
		})
	}
}

func TestADatabaseSizesMonthlyPricesAreItsNodesPublishedRatesOverTheMonth(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		arrange func(*env)
		owner   apitypes.BillingOwner
	}{
		{name: "on the platform's fleet", owner: apitypes.PlatformFleet},
		{name: "in a connected account", arrange: (*env).connectAccount, owner: apitypes.ConnectedCloud},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e := newFleetEnv(t)
			if c.arrange != nil {
				c.arrange(e)
			}
			var catalog apitypes.PricingCatalog
			if status := e.do("GET", "/v1/pricing", "", nil, &catalog); status != http.StatusOK || len(catalog.DatabaseRates) != 2 {
				t.Fatalf("pricing: %d with database rates %+v, want a primary's and a standby's", status, catalog.DatabaseRates)
			}
			month := func(rate apitypes.DatabaseRate, size apitypes.DatabaseSize) int64 {
				for _, shape := range rate.ShapeRates {
					if shape.BillingOwner == c.owner {
						hour := int64(size.CpuMillis)*shape.NanosPerCpuHour/1000 + size.MemoryBytes/(1<<30)*shape.NanosPerMemoryGibHour
						return hour * int64(rate.MonthHours)
					}
				}
				t.Fatalf("the database rate with standby %v has no %s rates", rate.Standby, c.owner)
				return 0
			}
			var primary, standby apitypes.DatabaseRate
			for _, rate := range catalog.DatabaseRates {
				if rate.Standby {
					standby = rate
				} else {
					primary = rate
				}
			}
			for _, size := range e.databaseOptions().Sizes {
				single := month(primary, size)
				if single <= 0 || size.MonthlyNanos != single || size.HighAvailabilityMonthlyNanos != single+month(standby, size) {
					t.Errorf("size %s costs %d a month and %d with high availability, want %d and %d from the published rates",
						size.Name, size.MonthlyNanos, size.HighAvailabilityMonthlyNanos, single, single+month(standby, size))
				}
			}
			if sizes := e.databaseOptions().Sizes; c.owner == apitypes.PlatformFleet && !slices.Equal(catalog.DatabaseSizes, sizes) {
				t.Errorf("the pricing catalog lists sizes %+v, want the workspace's %+v", catalog.DatabaseSizes, sizes)
			}
		})
	}
}

func TestADatabaseRequestThatCannotBeMetIsInvalid(t *testing.T) {
	t.Parallel()
	e := newFleetEnv(t)
	options := e.databaseOptions()
	size, volume := options.Sizes[0].Name, options.Volume
	db := e.createDatabase(e.postgresRequest("kept"))
	create, update := databasesPath, databasesPath+"/"+db.Id.String()
	for _, c := range []struct {
		name, method, path string
		body               map[string]any
	}{
		{"a name that is no host label", "POST", create, map[string]any{"name": "Orders_1", "engine": "postgres", "size": size}},
		{"an unknown engine", "POST", create, map[string]any{"name": "orders", "engine": "papyrus", "size": size}},
		{"an unknown size", "POST", create, map[string]any{"name": "orders", "engine": "postgres", "size": "boundless"}},
		{"an unknown mode", "POST", create, map[string]any{"name": "orders", "engine": "postgres", "size": size, "mode": "lossy"}},
		{"Postgres as a cache", "POST", create, map[string]any{"name": "orders", "engine": "postgres", "size": size, "mode": "cache"}},
		{"a volume on a cache", "POST", create, map[string]any{"name": "orders", "engine": "valkey", "size": size, "mode": "cache", "volume_gib": volume.MinGib}},
		{"a volume below the minimum", "POST", create, map[string]any{"name": "orders", "engine": "postgres", "size": size, "volume_gib": volume.MinGib - 1}},
		{"a volume above the maximum", "POST", create, map[string]any{"name": "orders", "engine": "postgres", "size": size, "volume_gib": volume.MaxGib + 1}},
		{"neither an engine nor a backup", "POST", create, map[string]any{"name": "orders", "size": size}},
		{"a restore that names an engine", "POST", create, map[string]any{"name": "orders", "engine": "postgres", "size": size, "restore_from": uuid.NewString()}},
		{"a name that ends as a read address does", "POST", create, map[string]any{"name": "orders-ro", "engine": "postgres", "size": size}},
		{"a name that ends as the secret of a public address does", "POST", create, map[string]any{"name": "orders-public", "engine": "postgres", "size": size}},
		{"high availability under a name too long for its read address", "POST", create, map[string]any{"name": strings.Repeat("a", 63), "engine": "postgres", "size": size, "high_availability": true}},
		{"a create with a field the contract lacks", "POST", create, map[string]any{"name": "orders", "engine": "postgres", "size": size, "standbys": 1}},
		{"an update that changes nothing", "PATCH", update, map[string]any{}},
		{"an update with a field the contract lacks", "PATCH", update, map[string]any{"standbys": 1}},
		{"an update to an unknown size", "PATCH", update, map[string]any{"size": "boundless"}},
		{"an update that shrinks the volume", "PATCH", update, map[string]any{"volume_gib": db.Volume.TargetGib - 1}},
		{"a volume that grows by itself to no limit", "PATCH", update, map[string]any{"volume_auto_grow": true}},
	} {
		var refused apitypes.Error
		if status := e.do(c.method, c.path, e.owner, c.body, &refused); status != http.StatusBadRequest || refused.Code != apitypes.InvalidRequest {
			t.Errorf("%s: %d %+v, want it refused as invalid", c.name, status, refused)
		}
	}
	var page apitypes.DatabasePage
	if status := e.do("GET", databasesPath, e.owner, nil, &page); status != 200 || len(page.Databases) != 1 ||
		page.Databases[0].Size != db.Size || *page.Databases[0].Volume != *db.Volume {
		t.Errorf("databases after refused requests: %d %+v, want only the first, unchanged", status, page)
	}
}

func TestADatabaseIsRefusedWhileAUsersAppHasItsAppName(t *testing.T) {
	t.Parallel()
	e := newFleetEnv(t)
	e.deployApp(control.DatabaseApp)
	var refused apitypes.Error
	if status := e.do("POST", databasesPath, e.owner, e.postgresRequest("orders"), &refused); status != http.StatusConflict || refused.Code != apitypes.Conflict {
		t.Fatalf("create beside a user app named %s: %d %+v, want a conflict", control.DatabaseApp, status, refused)
	}
}

func TestACreatedDatabaseHasItsDefaultCredentialAndItsInternalSecrets(t *testing.T) {
	t.Parallel()
	e := newFleetEnv(t)
	options := e.databaseOptions()
	db := e.createDatabase(e.postgresRequest("orders"))
	if db.CpuMillis == 0 || db.MemoryBytes == 0 || db.Volume == nil || db.Volume.TargetGib != options.Volume.DefaultGib {
		t.Fatalf("created database: %+v, want its size and a volume of the default %d GiB", db, options.Volume.DefaultGib)
	}
	limit := db.Volume.TargetGib * 2
	var grows apitypes.Database
	if status := e.do("PATCH", databasesPath+"/"+db.Id.String(), e.owner,
		apitypes.UpdateDatabaseRequest{VolumeAutoGrow: new(true), VolumeAutoGrowLimitGib: new(int32(limit))}, &grows); status != 200 ||
		grows.Volume.AutoGrowLimitGib == nil || *grows.Volume.AutoGrowLimitGib != limit || options.Volume.AutoGrow.StepMinGib <= 0 {
		t.Fatalf("a volume told to grow by itself: %d %+v under the rule %+v, want its limit of %d GiB and a rule",
			status, grows.Volume, options.Volume.AutoGrow, limit)
	}
	var page apitypes.DatabaseCredentialPage
	if status := e.do("GET", databasesPath+"/"+db.Id.String()+"/credentials", e.owner, nil, &page); status != 200 || len(page.Credentials) != 1 ||
		!page.Credentials[0].Default || page.Credentials[0].Access != apitypes.CredentialAdmin || page.Credentials[0].Username != "postgres" ||
		page.Credentials[0].UrlSecret != nil {
		t.Fatalf("credentials: %d %+v, want only the default, an admin known as postgres, with no URL on the internet", status, page)
	}
	internal := databases.SecretsOf("orders", databases.DefaultCredential)
	var secret apitypes.Secret
	if status := e.do("GET", "/v1/workspaces/acme/secrets/"+*internal.Password, e.owner, nil, &secret); status != 200 {
		t.Errorf("password secret %q: %d, want it to exist", *internal.Password, status)
	}
	var url apitypes.SecretValue
	if status := e.do("GET", "/v1/workspaces/acme/secrets/"+internal.URL+"/value", e.owner, nil, &url); status != 200 || !strings.Contains(url.Value, "@orders.db.internal:") {
		t.Errorf("url secret %q: %d %q, want a URL to orders.db.internal", internal.URL, status, url.Value)
	}
}

func TestADatabasesCredentialsAreCreatedRotatedAndDeletedThroughTheAPI(t *testing.T) {
	t.Parallel()
	e := newFleetEnv(t)
	db := e.createDatabase(e.postgresRequest("orders"))
	credentials := databasesPath + "/" + db.Id.String() + "/credentials"
	var made apitypes.DatabaseCredential
	if status := e.do("POST", credentials, e.owner, apitypes.CreateDatabaseCredentialRequest{Name: "reporting"}, &made); status != http.StatusCreated ||
		made.Access != apitypes.CredentialReadWrite || made.Default || made.Username != "reporting" || made.State != apitypes.CredentialApplying {
		t.Fatalf("create: %d %+v, want a read_write credential known as reporting that the engine has yet to take", status, made)
	}
	var got apitypes.DatabaseCredential
	if status := e.do("GET", credentials+"/reporting", e.owner, nil, &got); status != 200 || got.Name != made.Name || got.Access != made.Access {
		t.Errorf("get: %d %+v, want %+v", status, got, made)
	}
	var rotated apitypes.DatabaseCredentialRotation
	if status := e.do("POST", credentials+"/reporting/rotate", e.owner, nil, &rotated); status != 200 ||
		!rotated.Credential.RotatedAt.After(made.RotatedAt) || len(rotated.RestartedWorkloads) != 0 {
		t.Errorf("rotate: %d %+v, want it rotated and no workload restarted", status, rotated)
	}
	for _, c := range []struct {
		name, method, path string
		body               any
		status             int
		code               apitypes.ErrorCode
	}{
		{"a name taken", "POST", credentials, apitypes.CreateDatabaseCredentialRequest{Name: "reporting"}, http.StatusConflict, apitypes.Conflict},
		{"a name the engine reserves", "POST", credentials, apitypes.CreateDatabaseCredentialRequest{Name: "pg_monitor"}, http.StatusBadRequest, apitypes.InvalidRequest},
		{"the default credential", "DELETE", credentials + "/default", nil, http.StatusConflict, apitypes.Conflict},
		{"an unknown credential", "GET", credentials + "/nobody", nil, http.StatusNotFound, apitypes.NotFound},
	} {
		var refused apitypes.Error
		if status := e.do(c.method, c.path, e.owner, c.body, &refused); status != c.status || refused.Code != c.code {
			t.Errorf("%s: %d %+v, want %d %s", c.name, status, refused, c.status, c.code)
		}
	}
	if status := e.do("DELETE", credentials+"/reporting", e.owner, nil, nil); status != http.StatusNoContent {
		t.Fatalf("delete: %d", status)
	}
	var page apitypes.DatabaseCredentialPage
	if status := e.do("GET", credentials, e.owner, nil, &page); status != 200 || len(page.Credentials) != 1 || !page.Credentials[0].Default {
		t.Errorf("credentials after the delete: %d %+v, want only the default", status, page)
	}
}

func TestADatabasesHighAvailabilityIsAskedForShownAndChangedThroughTheAPI(t *testing.T) {
	t.Parallel()
	e := newFleetEnv(t)
	request := e.postgresRequest("orders")
	request.HighAvailability = new(true)
	created := e.createDatabase(request)
	path := databasesPath + "/" + created.Id.String()
	replicated := func(step string, db apitypes.Database) {
		t.Helper()
		if !db.HighAvailability || db.SyncState == nil || *db.SyncState != apitypes.Solo {
			t.Fatalf("%s: %+v, want high availability, committing alone", step, db)
		}
	}
	replicated("the created database", created)
	readURL := databases.SecretsOf("orders", databases.DefaultCredential).ReadURL
	var url apitypes.SecretValue
	if status := e.do("GET", "/v1/workspaces/acme/secrets/"+readURL+"/value", e.owner, nil, &url); status != 200 ||
		!strings.Contains(url.Value, "@orders-ro.db.internal:") {
		t.Errorf("read url secret %q: %d, want a URL to the read address", readURL, status)
	}
	roles := func(db apitypes.Database) []apitypes.DatabaseNodeRole {
		var out []apitypes.DatabaseNodeRole
		for _, node := range pick.Value(db.Nodes) {
			out = append(out, node.Role)
		}
		return out
	}
	both := []apitypes.DatabaseNodeRole{apitypes.Primary, apitypes.Standby}
	var read apitypes.Database
	if status := e.do("GET", path, e.owner, nil, &read); status != 200 || !slices.Equal(roles(read), both) || (*read.Nodes)[1].Streaming == nil {
		t.Fatalf("read database: %d %+v, want its primary then its standby, which says whether it streams", status, read.Nodes)
	}
	replicated("the read database", read)
	var page apitypes.DatabasePage
	if status := e.do("GET", databasesPath, e.owner, nil, &page); status != 200 || len(page.Databases) != 1 {
		t.Fatalf("listed databases: %d %+v, want the one database and not its replica", status, page)
	}
	replicated("the listed database", page.Databases[0])

	dbtest.Exec(t, e.pool, `
update databases root set primary_id = replica.id from databases replica where replica.replica_of = root.id and root.id = $1`, created.Id)
	if status := e.do("GET", path, e.owner, nil, &read); status != 200 || !slices.Equal(roles(read), both) || read.WorkloadId == created.WorkloadId {
		t.Fatalf("after the replica became primary: %d %+v, want the primary listed first and the database running its workload", status, read)
	}
	dbtest.Exec(t, e.pool, `update databases set primary_id = id where id = $1`, created.Id)

	var alone apitypes.Database
	if status := e.do("PATCH", path, e.owner, apitypes.UpdateDatabaseRequest{HighAvailability: new(false)}, &alone); status != 200 ||
		alone.HighAvailability || alone.SyncState != nil || len(roles(alone)) != 1 {
		t.Fatalf("without high availability: %d %+v, want no sync state and one node", status, alone)
	}
	if status := e.do("GET", "/v1/workspaces/acme/secrets/"+readURL, e.owner, nil, nil); status != http.StatusNotFound {
		t.Errorf("read url secret without the replica: %d, want it gone", status)
	}
	var again apitypes.Database
	if status := e.do("PATCH", path, e.owner, apitypes.UpdateDatabaseRequest{HighAvailability: new(true)}, &again); status != 200 {
		t.Fatalf("turning high availability on again: %d", status)
	}
	replicated("the database with high availability again", again)
}

func TestADatabasesPublicAddressIsOpenedShownAndClosedThroughTheAPI(t *testing.T) {
	t.Parallel()
	e := newFleetEnv(t)
	request := e.postgresRequest("orders")
	request.HighAvailability, request.Public = new(true), new(true)
	created := e.createDatabase(request)
	path := databasesPath + "/" + created.Id.String()
	value := func(secret string) (int, string) {
		var got apitypes.SecretValue
		return e.do("GET", "/v1/workspaces/acme/secrets/"+secret+"/value", e.owner, nil, &got), got.Value
	}
	credential := func() apitypes.DatabaseCredential {
		var got apitypes.DatabaseCredential
		if status := e.do("GET", path+"/credentials/default", e.owner, nil, &got); status != 200 {
			t.Fatalf("default credential: %d", status)
		}
		return got
	}
	public := func(step string, db apitypes.Database) {
		t.Helper()
		c := credential()
		if db.Public == nil || !*db.Public || db.PublicHost == nil || db.PublicPort == nil || db.PublicReadHost == nil ||
			!strings.HasSuffix(tcpURL, fmt.Sprintf(":%d", *db.PublicPort)) || c.UrlSecret == nil || c.ReadUrlSecret == nil {
			t.Fatalf("%s: %+v, want it public with a host, a read host, the TCP edge's port and a secret for each", step, db)
		}
		for secret, host := range map[string]string{*c.UrlSecret: *db.PublicHost, *c.ReadUrlSecret: *db.PublicReadHost} {
			if status, url := value(secret); status != 200 || !strings.Contains(url, fmt.Sprintf("@%s:%d/", host, *db.PublicPort)) {
				t.Fatalf("%s: secret %s: %d, want a URL to %s:%d", step, secret, status, host, *db.PublicPort)
			}
		}
	}
	public("the created database", created)
	opened := credential()
	var read apitypes.Database
	if status := e.do("GET", path, e.owner, nil, &read); status != 200 || *read.PublicHost != *created.PublicHost {
		t.Fatalf("read database: %d %+v, want the public host %s", status, read, *created.PublicHost)
	}
	public("the read database", read)
	var page apitypes.DatabasePage
	if status := e.do("GET", databasesPath, e.owner, nil, &page); status != 200 || len(page.Databases) != 1 {
		t.Fatalf("listed databases: %d %+v, want the one database", status, page)
	}
	public("the listed database", page.Databases[0])

	var closed apitypes.Database
	if status := e.do("PATCH", path, e.owner, apitypes.UpdateDatabaseRequest{Public: new(false)}, &closed); status != 200 ||
		closed.Public == nil || *closed.Public || closed.PublicHost != nil || closed.PublicPort != nil || closed.PublicReadHost != nil {
		t.Fatalf("the closed database: %d %+v, want it not public, with no public host, port or secret", status, closed)
	}
	if c := credential(); c.UrlSecret != nil || c.ReadUrlSecret != nil {
		t.Errorf("the default credential after the address closed: %+v, want no secret on the internet", c)
	}
	for _, secret := range []string{*opened.UrlSecret, *opened.ReadUrlSecret} {
		if status, _ := value(secret); status != http.StatusNotFound {
			t.Errorf("secret %s after the address closed: %d, want it gone", secret, status)
		}
	}
	var reopened apitypes.Database
	if status := e.do("PATCH", path, e.owner, apitypes.UpdateDatabaseRequest{Public: new(true)}, &reopened); status != 200 {
		t.Fatalf("opening the address again: %d", status)
	}
	public("the database opened again", reopened)
}

func TestDeletingADatabaseReturnsItsFinalBackupWhichStaysListed(t *testing.T) {
	t.Parallel()
	e := newFleetEnv(t)
	db := e.createDatabase(e.postgresRequest("orders"))
	e.runEngine(db)
	path := databasesPath + "/" + db.Id.String()
	var deleted apitypes.DatabaseDeletion
	if status := e.do("DELETE", path, e.owner, nil, &deleted); status != 200 || deleted.FinalBackupId == nil {
		t.Fatalf("delete: %d %+v, want a final backup", status, deleted)
	}
	var gone apitypes.Error
	if status := e.do("GET", path, e.owner, nil, &gone); status != http.StatusNotFound {
		t.Errorf("the deleted database: %d, want not found", status)
	}
	for _, query := range []string{"", "?database_id=" + db.Id.String()} {
		var page apitypes.DatabaseBackupPage
		status := e.do("GET", "/v1/workspaces/acme/database-backups"+query, e.owner, nil, &page)
		if status != 200 || len(page.Backups) != 1 || page.Backups[0].Id != *deleted.FinalBackupId ||
			page.Backups[0].DatabaseId != db.Id || page.Backups[0].Kind != apitypes.DatabaseBackupKindFinal {
			t.Errorf("backups%s after the delete: %d %+v, want the final backup %s", query, status, page, deleted.FinalBackupId)
		}
	}
}

func TestDatabasesAndBackupsAreListedInPages(t *testing.T) {
	t.Parallel()
	e := newFleetEnv(t)
	names := []string{"ledger", "orders", "sessions"}
	backups := map[uuid.UUID]bool{}
	for _, name := range names {
		db := e.createDatabase(e.postgresRequest(name))
		e.runEngine(db)
		backups[e.backUp(db).Id] = true
	}
	var listed []string
	for cursor, pages := "", 0; ; pages++ {
		var page apitypes.DatabasePage
		if status := e.do("GET", databasesPath+"?limit=2"+cursor, e.owner, nil, &page); status != 200 || len(page.Databases) > 2 || pages > len(names) {
			t.Fatalf("page %d of databases: %d %+v", pages, status, page)
		}
		for _, db := range page.Databases {
			listed = append(listed, db.Name)
		}
		if page.NextCursor == nil {
			break
		}
		cursor = "&cursor=" + *page.NextCursor
	}
	if strings.Join(listed, " ") != strings.Join(names, " ") {
		t.Errorf("databases over pages of two: %v, want %v", listed, names)
	}
	for name, want := range map[string]int{names[1]: 1, "order": 0} {
		var named apitypes.DatabasePage
		if status := e.do("GET", databasesPath+"?name="+name, e.owner, nil, &named); status != 200 || len(named.Databases) != want ||
			(want == 1 && named.Databases[0].Name != name) {
			t.Errorf("databases named %s: %d %+v, want %d", name, status, named, want)
		}
	}
	seen := 0
	for cursor, pages := "", 0; ; pages++ {
		var page apitypes.DatabaseBackupPage
		if status := e.do("GET", "/v1/workspaces/acme/database-backups?limit=2"+cursor, e.owner, nil, &page); status != 200 || len(page.Backups) > 2 || pages > len(names) {
			t.Fatalf("page %d of backups: %d %+v", pages, status, page)
		}
		for _, backup := range page.Backups {
			if !backups[backup.Id] {
				t.Errorf("backup %s listed twice or never taken", backup.Id)
			}
			delete(backups, backup.Id)
			seen++
		}
		if page.NextCursor == nil {
			break
		}
		cursor = "&cursor=" + *page.NextCursor
	}
	if seen != len(names) || len(backups) != 0 {
		t.Errorf("backups over pages of two: %d listed and %d missed, want each of %d once", seen, len(backups), len(names))
	}
}

func TestABackupShowsTheSizeItIsBilledFor(t *testing.T) {
	t.Parallel()
	e := newFleetEnv(t)
	db := e.createDatabase(e.postgresRequest("orders"))
	e.runEngine(db)
	backup := e.backUp(db)
	const disk, held int64 = 16106127360, 10493624320
	dbtest.Exec(t, e.pool, "update block_volume_snapshots set state = 'ready', bytes = $2, data_bytes = $3 where id = $1", backup.Id, disk, held)
	var shown apitypes.DatabaseBackup
	status := e.do("GET", "/v1/workspaces/acme/database-backups/"+backup.Id.String(), e.owner, nil, &shown)
	if got, billed := pick.Value(shown.Bytes), pick.Value(shown.BilledBytes); status != 200 || got != disk || billed != held {
		t.Fatalf("the backup: %d, a %d byte disk billed for %d, want a %d byte disk billed for the %d bytes it holds", status, got, billed, disk, held)
	}
}

func TestAnotherWorkspaceFindsNeitherADatabaseNorItsBackup(t *testing.T) {
	t.Parallel()
	e := newFleetEnv(t)
	db := e.createDatabase(e.postgresRequest("orders"))
	e.runEngine(db)
	backup := e.backUp(db)
	if _, err := e.identity.CreateWorkspace(t.Context(), "other", "owner@example.com"); err != nil {
		t.Fatal(err)
	}
	database, kept := "/databases/"+db.Id.String(), "/database-backups/"+backup.Id.String()
	for _, call := range []struct {
		method, path string
		body         any
	}{
		{"GET", database, nil},
		{"PATCH", database, apitypes.UpdateDatabaseRequest{Size: &db.Size}},
		{"DELETE", database, nil},
		{"POST", database + "/start", nil},
		{"POST", database + "/stop", nil},
		{"GET", database + "/logs", nil},
		{"POST", database + "/backups", nil},
		{"GET", database + "/credentials", nil},
		{"POST", database + "/credentials", apitypes.CreateDatabaseCredentialRequest{Name: "reporting"}},
		{"GET", database + "/credentials/default", nil},
		{"POST", database + "/credentials/default/rotate", nil},
		{"DELETE", database + "/credentials/default", nil},
		{"GET", kept, nil},
		{"DELETE", kept, nil},
		{"POST", "/databases", apitypes.CreateDatabaseRequest{Name: "copy", Size: db.Size, RestoreFrom: &backup.Id}},
	} {
		var refused apitypes.Error
		if status := e.do(call.method, "/v1/workspaces/other"+call.path, e.owner, call.body, &refused); status != http.StatusNotFound || refused.Code != apitypes.NotFound {
			t.Errorf("%s %s from another workspace: %d %+v, want not found", call.method, call.path, status, refused)
		}
	}
	var databasesSeen apitypes.DatabasePage
	if status := e.do("GET", "/v1/workspaces/other/databases", e.owner, nil, &databasesSeen); status != 200 || len(databasesSeen.Databases) != 0 {
		t.Errorf("another workspace's databases: %d %+v, want none", status, databasesSeen)
	}
	for _, query := range []string{"", "?database_id=" + db.Id.String()} {
		var backupsSeen apitypes.DatabaseBackupPage
		if status := e.do("GET", "/v1/workspaces/other/database-backups"+query, e.owner, nil, &backupsSeen); status != 200 || len(backupsSeen.Backups) != 0 {
			t.Errorf("another workspace's backups%s: %d %+v, want none", query, status, backupsSeen)
		}
	}
	if status := e.do("GET", "/v1/workspaces/acme"+database, e.owner, nil, nil); status != 200 {
		t.Errorf("the database after another workspace's calls: %d, want it kept", status)
	}
	if status := e.do("GET", "/v1/workspaces/acme"+kept, e.owner, nil, nil); status != 200 {
		t.Errorf("the backup after another workspace's calls: %d, want it kept", status)
	}
}

func TestADatabasesEngineOutputAndMetricsAreReadable(t *testing.T) {
	t.Parallel()
	e := newFleetEnv(t)
	db := e.createDatabase(apitypes.CreateDatabaseRequest{
		Name: "sessions", Engine: new(apitypes.Valkey), Mode: new(apitypes.Cache), Size: e.databaseOptions().Sizes[0].Name,
	})
	engine := e.runEngine(db)
	lines := []string{
		"Server initialized\n",
		"2026-12-10 16:58:14.406 UTC [110] LOG:  checkpoint starting: time\n",
		"2026-12-10 16:58:15.001 UTC [212] FATAL:  password authentication failed for user \"reader\"\n",
		"2026-12-10 16:58:15.001 UTC [212] DETAIL:  Connection matched file \"pg_hba.conf\" line 3\n",
		"2026-12-10 16:58:15.200 UTC [110] DETAIL:  wrote 12 buffers\n",
		"Ready to accept connections\n",
	}
	out, bad := execution.LogStdout, execution.LogStderr
	wrote := []execution.LogStream{out, bad, bad, bad, bad, out}
	reads := []execution.LogStream{out, out, bad, bad, out, out}
	logged := make([]execution.ContainerLogLine, len(lines))
	for n, line := range lines {
		logged[n] = execution.ContainerLogLine{LogLine: execution.LogLine{Stream: wrote[n], Data: line, Time: time.Now()}}
	}
	if err := e.execution.AppendContainerLogs(t.Context(), engine.Host, execution.ContainerID(engine.Container), logged); err != nil {
		t.Fatal(err)
	}
	path := databasesPath + "/" + db.Id.String()
	var running apitypes.Database
	if status := e.do("GET", path, e.owner, nil, &running); status != 200 || running.ContainerId == nil {
		t.Fatalf("running database: %d %+v, want its container", status, running)
	}
	metrics := "/v1/workspaces/acme/containers/" + running.ContainerId.String() + "/metrics"
	if status := e.do("GET", metrics, e.owner, nil, nil); status != 200 {
		t.Errorf("metrics of the database's container: %d, want them served", status)
	}
	dbtest.Exec(t, e.pool, "update containers set state = 'stopped', stop_reason = 'start_failed', stopped_at = now() where id = $1", engine.Container)
	var last apitypes.ContainerLogEntry
	if status := e.do("GET", path+"/logs?tail=1", e.owner, nil, &last); status != 200 || last.Data != lines[len(lines)-1] {
		t.Errorf("the last line after the container stopped: %d %+v, want %q", status, last, lines[len(lines)-1])
	}
	resp, err := e.send("GET", path+"/logs", e.owner, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	all, err := io.ReadAll(resp.Body)
	if err != nil || bytes.Count(all, []byte{10}) != len(lines) || !strings.Contains(string(all), strings.TrimSpace(lines[0])) {
		t.Errorf("all lines after the container stopped: %q %v, want each", all, err)
	}
	for n, raw := range bytes.Split(bytes.TrimSpace(all), []byte{10}) {
		var entry apitypes.ContainerLogEntry
		if err := json.Unmarshal(raw, &entry); err != nil || n >= len(reads) || string(entry.Stream) != string(reads[n]) {
			t.Errorf("line %d reads as %+v %v, want an engine's own log level to decide its stream: %s", n, entry, err, reads[min(n, len(reads)-1)])
		}
	}
}
