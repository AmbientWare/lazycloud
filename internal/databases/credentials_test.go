package databases_test

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/databases"
	"github.com/AmbientWare/lazycloud/internal/secrets"
	"github.com/AmbientWare/lazycloud/internal/storage"
)

func (n *node) orders() databases.NodeOrders {
	n.f.t.Helper()
	return n.next(n.last)
}

func (n *node) applies(version int64, failed ...string) {
	n.f.t.Helper()
	n.last.CredentialsApplied, n.last.CredentialsFailed = version, failed
	n.orders()
}

func (f *fixture) credential(db databases.Database, name databases.CredentialName) databases.Credential {
	f.t.Helper()
	c, err := f.databases.GetCredential(f.t.Context(), f.ws, db.ID, name)
	if err != nil {
		f.t.Fatal(err)
	}
	return c
}

func (f *fixture) secretHeld(name string) bool {
	f.t.Helper()
	_, err := f.secrets.Get(f.t.Context(), f.ws, name)
	if _, gone := errors.AsType[*secrets.NotFoundError](err); gone {
		return false
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return true
}

func signsIn(t *testing.T, engine apitypes.DatabaseEngine, verifier, password string) bool {
	t.Helper()
	if engine == apitypes.Valkey {
		sum := sha256.Sum256([]byte(password))
		return verifier == "#"+hex.EncodeToString(sum[:])
	}
	var iterations, salt, stored string
	if parts := strings.Split(strings.TrimPrefix(verifier, "SCRAM-SHA-256$"), "$"); len(parts) == 2 {
		iterations, salt, _ = strings.Cut(parts[0], ":")
		stored, _, _ = strings.Cut(parts[1], ":")
	}
	count, err := strconv.Atoi(iterations)
	if err != nil {
		t.Fatalf("verifier %q is no SCRAM-SHA-256 secret", verifier)
	}
	saltBytes, err := base64.StdEncoding.DecodeString(salt)
	if err != nil {
		t.Fatal(err)
	}
	salted, err := pbkdf2.Key(sha256.New, password, saltBytes, count, sha256.Size)
	if err != nil {
		t.Fatal(err)
	}
	mac := hmac.New(sha256.New, salted)
	mac.Write([]byte("Client Key"))
	sum := sha256.Sum256(mac.Sum(nil))
	return base64.StdEncoding.EncodeToString(sum[:]) == stored
}

func TestACredentialsURLAndTheUserItsNodesHoldChangeTogether(t *testing.T) {
	t.Parallel()
	for _, engine := range []apitypes.DatabaseEngine{apitypes.Postgres, apitypes.Valkey} {
		t.Run(string(engine), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			db := f.create(engine, false)
			primary := f.run(f.nodes(db.ID)[0])
			primary.asPrimary(false, false)
			version := primary.orders().Directive.CredentialsVersion
			matches := func(step string, name databases.CredentialName, want *databases.Access) {
				t.Helper()
				orders := primary.orders()
				if orders.Directive.CredentialsVersion <= version || orders.Secrets.EnginePassword == "" {
					t.Fatalf("%s: credentials version %d after %d and an engine password %t, want a later version and a password",
						step, orders.Directive.CredentialsVersion, version, orders.Secrets.EnginePassword != "")
				}
				version = orders.Directive.CredentialsVersion
				username := f.credential(db, databases.DefaultCredential).Username
				if name != databases.DefaultCredential {
					username = string(name)
				}
				at := slices.IndexFunc(orders.Secrets.Credentials, func(c databases.NodeCredential) bool { return c.Username == username })
				secret := databases.SecretsOf("orders", name).URL
				if want == nil {
					if at >= 0 || f.secretHeld(secret) {
						t.Fatalf("%s: the nodes hold %s %t and its URL secret %s is held %t, want neither", step, username, at >= 0, secret, f.secretHeld(secret))
					}
					return
				}
				if at < 0 || orders.Secrets.Credentials[at].Access != *want {
					t.Fatalf("%s: the nodes hold %+v, want %s with %s access", step, orders.Secrets.Credentials, username, *want)
				}
				u, err := url.Parse(f.secretValues(secret)[secret])
				if err != nil {
					t.Fatal(err)
				}
				password, _ := u.User.Password()
				if u.Hostname() != "orders.db.internal" || !signsIn(t, engine, orders.Secrets.Credentials[at].Verifier, password) {
					t.Fatalf("%s: URL %s, want one at orders.db.internal whose password the nodes' user %s takes", step, u.Redacted(), username)
				}
			}

			admin, readOnly := databases.AccessAdmin, databases.AccessReadOnly
			if _, err := f.databases.RotateCredential(t.Context(), f.ws, db.ID, databases.DefaultCredential); err != nil {
				t.Fatal(err)
			}
			matches("the default credential rotated", databases.DefaultCredential, &admin)
			if _, err := f.databases.CreateCredential(t.Context(), f.ws, db.ID, "reporting", readOnly); err != nil {
				t.Fatal(err)
			}
			matches("a credential created", "reporting", &readOnly)
			before := f.secretValues(databases.SecretsOf("orders", "reporting").URL)
			if _, err := f.databases.RotateCredential(t.Context(), f.ws, db.ID, "reporting"); err != nil {
				t.Fatal(err)
			}
			matches("the credential rotated", "reporting", &readOnly)
			if after := f.secretValues(databases.SecretsOf("orders", "reporting").URL); after[databases.SecretsOf("orders", "reporting").URL] ==
				before[databases.SecretsOf("orders", "reporting").URL] {
				t.Error("the rotated credential's URL kept its password")
			}
			if err := f.databases.DeleteCredential(t.Context(), f.ws, db.ID, "reporting"); err != nil {
				t.Fatal(err)
			}
			matches("the credential deleted", "reporting", nil)
			var refused *apitypes.Error
			if err := f.databases.DeleteCredential(t.Context(), f.ws, db.ID, databases.DefaultCredential); !errors.As(err, &refused) || refused.Code != apitypes.Conflict {
				t.Errorf("deleting the default credential: %v, want a conflict", err)
			}
		})
	}
}

func TestACredentialNameTheEngineOrItsSecretsKeepIsRefused(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	db := f.postgres()
	for _, tc := range []struct {
		name databases.CredentialName
		kept bool
	}{
		{"reporting", true},
		{"etl_2", true},
		{"Reporting", false},
		{"2etl", false},
		{"etl_", false},
		{databases.CredentialName(strings.Repeat("a", 32)), false},
		{"etl__nightly", false},
		{"etl_ro", false},
		{"etl_public", false},
		{"default", false},
		{"postgres", false},
		{"public", false},
		{"current_user", false},
		{"pg_monitor", false},
		{"lazycloud_probe", false},
	} {
		_, err := f.databases.CreateCredential(t.Context(), f.ws, db.ID, tc.name, databases.AccessReadWrite)
		var refused *apitypes.Error
		if tc.kept && err != nil || !tc.kept && (!errors.As(err, &refused) || refused.Code != apitypes.InvalidRequest) {
			t.Errorf("credential %s: %v, want it kept %t or refused as invalid", tc.name, err, tc.kept)
		}
	}
}

func TestADatabaseHoldsNoMoreCredentialsThanItsLimit(t *testing.T) {
	t.Parallel()
	f := newFixture(t, func(_ *storage.Config, config *databases.Config) { config.MaxCredentials = 2 })
	db := f.postgres()
	if _, err := f.databases.CreateCredential(t.Context(), f.ws, db.ID, "reporting", databases.AccessReadOnly); err != nil {
		t.Fatal(err)
	}
	var refused *apitypes.Error
	if _, err := f.databases.CreateCredential(t.Context(), f.ws, db.ID, "etl", databases.AccessReadOnly); !errors.As(err, &refused) || refused.Code != apitypes.LimitReached {
		t.Errorf("a credential past the limit with the default counted: %v, want the limit reached", err)
	}
}

func TestACredentialIsReadyOnceEveryNodeThatHoldsItsUserTookIt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		engine          apitypes.DatabaseEngine
		standbyRequired bool
	}{
		{apitypes.Postgres, false},
		{apitypes.Valkey, true},
	} {
		t.Run(string(tc.engine), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			p := f.streaming(tc.engine)
			if _, err := f.databases.CreateCredential(t.Context(), f.ws, p.db.ID, "reporting", databases.AccessReadWrite); err != nil {
				t.Fatal(err)
			}
			state := func(step string, want databases.CredentialState) {
				t.Helper()
				if c := f.credential(p.db, "reporting"); c.State != want || (want == databases.CredentialFailed) != (c.Message != "") {
					t.Fatalf("%s: %s %q, want %s, with a message only when failed", step, c.State, c.Message, want)
				}
			}
			state("no node took it", databases.CredentialApplying)
			version := p.primary.orders().Directive.CredentialsVersion
			p.primary.applies(version)
			if tc.standbyRequired {
				state("the primary took it", databases.CredentialApplying)
			} else {
				state("the primary took it", databases.CredentialReady)
			}
			p.standby.applies(version)
			state("both nodes took it", databases.CredentialReady)
			p.standby.applies(version, "reporting")
			if tc.standbyRequired {
				state("the standby refused it", databases.CredentialFailed)
			} else {
				state("the standby refused it", databases.CredentialReady)
			}
			p.primary.applies(version, "reporting")
			state("the primary refused it", databases.CredentialFailed)
		})
	}
}

func (f *fixture) receiving(workload, secret string) uuid.UUID {
	f.t.Helper()
	host := dbtest.NewHost(f.t, f.pool, 4000, 8<<30)
	release := dbtest.One[uuid.UUID](f.t, f.pool, `
with made as (insert into apps (workspace_id, name, state) values ($1, 'shop', 'active')
              on conflict (workspace_id, name) where state <> 'deleted' do nothing returning id),
     app as (select id from made union all select id from apps where workspace_id = $1 and name = 'shop' and state <> 'deleted' limit 1),
     wl as (insert into workloads (app_id, kind, name, desired_state, next_version)
            select id, 'endpoint', $2, 'active', 2 from app returning id)
insert into releases (workload_id, version, spec, spec_digest, source_sha256)
select id, 1, jsonb_build_object('secrets', jsonb_build_array($3::text)), sha256('spec'), sha256('src') from wl returning id`,
		uuid.UUID(f.ws), workload, secret)
	return dbtest.One[uuid.UUID](f.t, f.pool, `
with active as (update workloads w set active_release_id = $1 from releases r where r.id = $1 and w.id = r.workload_id returning w.id)
insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes, assigned_at, ready_at)
select $2, $1, active.id, 'ready', $3, 1, 1000, 1 << 30, now(), now() from active returning id`, release, uuid.UUID(f.ws), host)
}

func TestRotatingACredentialReplacesTheContainersThatReceiveItsSecretsOnceItsNodesTookIt(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	db := f.postgres()
	primary := f.run(f.nodes(db.ID)[0])
	primary.asPrimary(false, false)
	if _, err := f.databases.CreateCredential(t.Context(), f.ws, db.ID, "reporting", databases.AccessReadOnly); err != nil {
		t.Fatal(err)
	}
	receives := f.receiving("api", databases.SecretsOf("orders", "reporting").URL)
	other := f.receiving("worker", *databases.SecretsOf("orders", databases.DefaultCredential).Password)
	rotation, err := f.databases.RotateCredential(t.Context(), f.ws, db.ID, "reporting")
	if err != nil {
		t.Fatal(err)
	}
	if len(rotation.Restarted) != 1 || rotation.Restarted[0] != (secrets.Use{App: "shop", Kind: string(apitypes.WorkloadKindEndpoint), Workload: "api"}) {
		t.Errorf("restarted %+v, want only shop's endpoint api", rotation.Restarted)
	}
	for _, step := range []struct {
		name  string
		apply bool
		want  map[uuid.UUID]string
	}{
		{"before the nodes took the new password", false, map[uuid.UUID]string{receives: "ready", other: "ready"}},
		{"once the primary took it", true, map[uuid.UUID]string{receives: "draining", other: "ready"}},
	} {
		if step.apply {
			primary.applies(primary.orders().Directive.CredentialsVersion)
		}
		for container, want := range step.want {
			if got := dbtest.One[string](t, f.pool, "select state from containers where id = $1", container); got != want {
				t.Errorf("%s: container %s is %s, want %s", step.name, container, got, want)
			}
		}
	}
}

func TestACredentialIsNotDeletedWhileAWorkloadReceivesItsSecrets(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	db := f.postgres()
	if _, err := f.databases.CreateCredential(t.Context(), f.ws, db.ID, "reporting", databases.AccessReadOnly); err != nil {
		t.Fatal(err)
	}
	f.receiving("api", databases.SecretsOf("orders", "reporting").URL)
	var refused *apitypes.Error
	if err := f.databases.DeleteCredential(t.Context(), f.ws, db.ID, "reporting"); !errors.As(err, &refused) || refused.Code != apitypes.Conflict {
		t.Fatalf("delete: %v, want a conflict", err)
	}
	if c := f.credential(db, "reporting"); c.Name != "reporting" || !f.secretHeld(databases.SecretsOf("orders", "reporting").URL) {
		t.Errorf("after the refused delete: %+v, want the credential and its URL secret kept", c)
	}
}

func TestADatabaseMadeBeforeCredentialsKeepsItsPasswordAndDeploysItsNodesOnceItsHostsCanRunThem(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	db := f.create(apitypes.Postgres, true)
	var hosts []compute.HostID
	for _, n := range f.nodes(db.ID) {
		hosts = append(hosts, f.run(n).engine.Host)
	}
	names := databases.SecretsOf("orders", databases.DefaultCredential)
	urls := f.secretValues(names.URL, names.ReadURL)
	dbtest.Exec(t, f.pool, `delete from database_credentials where database_id = $1`, uuid.UUID(db.ID))
	dbtest.Exec(t, f.pool, `update databases set engine_password = null where id = $1`, uuid.UUID(db.ID))
	dbtest.Exec(t, f.pool, `
update releases r set spec = r.spec || jsonb_build_object('secrets', jsonb_build_array($2::text)), spec_digest = sha256('before credentials')
from databases d join workloads w on w.id = d.workload_id
where (d.id = $1 or d.replica_of = $1) and r.id = w.active_release_id`, uuid.UUID(db.ID), *names.Password)
	releases := func() []uuid.UUID {
		return dbtest.One[[]uuid.UUID](t, f.pool, `
select array_agg(w.active_release_id order by d.id) from databases d join workloads w on w.id = d.workload_id
where d.id = $1 or d.replica_of = $1`, uuid.UUID(db.ID))
	}
	before := releases()
	dbtest.Exec(t, f.pool, `update hosts set agent_features = '{}' where id = $1`, uuid.UUID(hosts[1]))
	if taken, err := f.databases.TakeUpCredentials(t.Context(), f.logger); err != nil || taken != 0 {
		t.Fatalf("with a host whose agent predates credentials: %d taken, %v; want none", taken, err)
	}
	if got := releases(); !slices.Equal(got, before) {
		t.Fatalf("releases %v while a host's agent predates credentials, want %v kept", got, before)
	}
	for _, change := range []struct {
		name string
		do   func() error
	}{
		{"a resize", func() error {
			_, err := f.databases.Update(t.Context(), f.ws, db.ID, databases.UpdateRequest{Size: new("large")})
			return err
		}},
		{"a public address", func() error {
			_, err := f.databases.Update(t.Context(), f.ws, db.ID, databases.UpdateRequest{Public: new(true)})
			return err
		}},
		{"a new credential", func() error {
			_, err := f.databases.CreateCredential(t.Context(), f.ws, db.ID, "reporting", databases.AccessReadOnly)
			return err
		}},
		{"a rotation", func() error {
			_, err := f.databases.RotateCredential(t.Context(), f.ws, db.ID, databases.DefaultCredential)
			return err
		}},
	} {
		var pending *apitypes.Error
		if err := change.do(); !errors.As(err, &pending) || pending.Code != apitypes.Unavailable {
			t.Fatalf("%s before credentials: %v, want unavailable", change.name, err)
		}
	}
	dbtest.Exec(t, f.pool, `update hosts set agent_features = array[$2::text] where id = $1`, uuid.UUID(hosts[1]), string(compute.AgentDatabaseCredentials))
	elsewhere := dbtest.NewHost(t, f.pool, 2000, 8<<30)
	dbtest.Exec(t, f.pool, `update hosts set kind = 'platform', account_id = null, market = 'on_demand', database_pool = true, agent_features = '{}'
where id = $1`, elsewhere)
	for pass, want := range []int{1, 0} {
		taken, err := f.databases.TakeUpCredentials(t.Context(), f.logger)
		if err != nil || taken != want {
			t.Fatalf("pass %d: %d taken, %v; want %d", pass, taken, err, want)
		}
	}
	after := releases()
	for n := range before {
		if after[n] == before[n] {
			t.Errorf("node %d kept release %s, want it deployed again", n, before[n])
		}
	}
	if got := f.secretValues(names.URL, names.ReadURL); got[names.URL] != urls[names.URL] || got[names.ReadURL] != urls[names.ReadURL] {
		t.Error("the URLs changed, want the password the database had")
	}
	if c := f.credential(db, databases.DefaultCredential); !c.Default || c.Access != databases.AccessAdmin {
		t.Errorf("default credential %+v, want the admin default", c)
	}
}
