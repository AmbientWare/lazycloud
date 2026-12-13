package databases_test

import (
	"errors"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/control"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/databases"
	"github.com/AmbientWare/lazycloud/internal/execution"
)

func (f *fixture) reached(host string) control.WorkloadID {
	f.t.Helper()
	label, _, _ := strings.Cut(host, ".")
	id, err := uuid.Parse(label[:strings.LastIndex(label, "-")])
	if err != nil {
		f.t.Fatalf("public host %q does not start with an id and a port: %v", host, err)
	}
	pod, err := f.execution.PublishedPod(f.t.Context(), id)
	if errors.Is(err, execution.ErrNotFound) {
		return control.WorkloadID{}
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return control.WorkloadID(pod.Workload)
}

func (f *fixture) update(id databases.ID, req databases.UpdateRequest) databases.Database {
	f.t.Helper()
	db, err := f.databases.Update(f.t.Context(), f.ws, id, req)
	if err != nil {
		f.t.Fatal(err)
	}
	return db
}

func (f *fixture) secretValues(names ...string) map[string]string {
	f.t.Helper()
	values, err := f.secrets.Resolve(f.t.Context(), f.ws, names)
	if err != nil {
		f.t.Fatal(err)
	}
	return values
}

func TestAPublicDatabaseAnswersOutsideAtItsPrimaryUntilItIsClosed(t *testing.T) {
	t.Parallel()
	yes, no := true, false
	for _, tc := range []struct {
		engine      apitypes.DatabaseEngine
		scheme      string
		query       string
		labeledUser bool
	}{
		{engine: apitypes.Postgres, scheme: "postgresql", query: "sslmode=require"},
		{engine: apitypes.Valkey, scheme: "rediss", labeledUser: true},
	} {
		t.Run(string(tc.engine), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			p := f.streaming(tc.engine)
			id := p.db.ID
			names := databases.SecretsOf("orders", databases.DefaultCredential)
			inside := []string{names.URL, *names.Password, names.ReadURL}
			if db := f.get(id); db.Public || db.PublicHost != nil || db.PublicReadHost != nil || db.PublicPort != nil || f.holdings().Secrets != len(inside) {
				t.Fatalf("a database nobody made public is %+v with %d secrets, want no public address and only its %d secrets", db, f.holdings().Secrets, len(inside))
			}
			before := f.secretValues(inside...)

			opened := f.update(id, databases.UpdateRequest{Public: &yes})
			port, _ := f.tcp.Port()
			if !opened.Public || opened.PublicHost == nil || opened.PublicReadHost == nil || *opened.PublicHost == *opened.PublicReadHost ||
				opened.PublicPort == nil || *opened.PublicPort != port {
				t.Fatalf("the opened database is %+v, want a public host, another for reads and the TCP edge's port %d", opened, port)
			}
			host, readHost := *opened.PublicHost, *opened.PublicReadHost
			outside := map[string]string{names.PublicURL: host, names.PublicReadURL: readHost}
			values := f.secretValues(append(inside, names.PublicURL, names.PublicReadURL)...)
			for name, at := range outside {
				u, err := url.Parse(values[name])
				if err != nil {
					t.Fatal(err)
				}
				inner, err := url.Parse(values[names.URL])
				if err != nil {
					t.Fatal(err)
				}
				user := inner.User.Username()
				if tc.labeledUser {
					label, _, _ := strings.Cut(at, ".")
					user = label + "." + user
				}
				if password, _ := u.User.Password(); u.Scheme != tc.scheme || u.Hostname() != at || u.Port() != strconv.Itoa(port) ||
					u.User.Username() != user || password != values[*names.Password] || u.RawQuery != tc.query {
					t.Fatalf("the public secret %s is not a %s URL to %s:%d as %s with the database's password that asks for TLS", name, tc.scheme, at, port, user)
				}
			}
			for _, name := range inside {
				if values[name] != before[name] {
					t.Fatalf("opening the public address changed the secret %s", name)
				}
			}
			if got, read := f.reached(host), f.reached(readHost); got != p.primary.of.Workload || read != p.standby.of.Workload {
				t.Fatalf("the public host reaches %s and the read one %s, want the primary %s and the streaming standby %s",
					uuid.UUID(got), uuid.UUID(read), uuid.UUID(p.primary.of.Workload), uuid.UUID(p.standby.of.Workload))
			}

			f.StopContainer(p.primary.engine)
			f.settle()
			if got := f.get(id); got.Primary != p.standby.id || got.PublicHost == nil || *got.PublicHost != host ||
				f.reached(host) != p.standby.of.Workload || f.reached(readHost) != p.standby.of.Workload {
				t.Fatalf("after the failover the database is %+v and its public host reaches %s, want the same host at the promoted node %s",
					got, uuid.UUID(f.reached(host)), uuid.UUID(p.standby.of.Workload))
			}

			alone := f.update(id, databases.UpdateRequest{HighAvailability: &no})
			if !alone.Public || alone.PublicHost == nil || *alone.PublicHost != host || alone.PublicReadHost != nil ||
				f.reached(readHost) != (control.WorkloadID{}) || f.holdings().Secrets != len(inside) {
				t.Fatalf("without its standby the public database is %+v with %d secrets, want its public host kept and the read one and its secret gone",
					alone, f.holdings().Secrets)
			}
			if got := f.update(id, databases.UpdateRequest{HighAvailability: &yes}); got.PublicReadHost == nil || f.reached(*got.PublicReadHost) != alone.Workload ||
				f.holdings().Secrets != len(inside)+len(outside) {
				t.Fatalf("with a standby again the public database is %+v with %d secrets, want a public read host at its primary and its secret", got, f.holdings().Secrets)
			}
			if _, err := f.databases.Stop(t.Context(), f.ws, id); err != nil || f.reached(host) != (control.WorkloadID{}) {
				t.Fatalf("the stopped database's public host reaches %s, %v; want nothing", uuid.UUID(f.reached(host)), err)
			}
			if _, err := f.databases.Start(t.Context(), f.ws, id); err != nil || f.reached(host) != alone.Workload {
				t.Fatalf("the started database's public host reaches %s, %v; want its primary again", uuid.UUID(f.reached(host)), err)
			}

			closed := f.update(id, databases.UpdateRequest{Public: &no})
			if closed.Public || closed.PublicHost != nil || closed.PublicReadHost != nil || closed.PublicPort != nil ||
				f.reached(host) != (control.WorkloadID{}) || f.holdings().Secrets != len(inside) {
				t.Fatalf("the closed database is %+v with %d secrets and its old host reaches %s, want no public address, secret or route",
					closed, f.holdings().Secrets, uuid.UUID(f.reached(host)))
			}
			reopened := f.update(id, databases.UpdateRequest{Public: &yes})
			if _, err := f.databases.Delete(t.Context(), f.ws, id, false); err != nil {
				t.Fatal(err)
			}
			if f.reached(*reopened.PublicHost) != (control.WorkloadID{}) || f.reached(*reopened.PublicReadHost) != (control.WorkloadID{}) || f.holdings().Secrets != 0 {
				t.Fatalf("the deleted database left %d secrets or a public host that still routes", f.holdings().Secrets)
			}
		})
	}
}

func TestAPublicAddressNeverTakesOrDeletesAnotherDatabasesSecret(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	yes := true
	orders := f.postgres()
	names := databases.SecretsOf("orders", databases.DefaultCredential)
	rivals := []string{names.PublicURL, names.ReadURL}
	for name, rival := range map[string]string{"ledger": "orders-public", "stock": "orders-ro"} {
		made, err := f.databases.Create(ctx, f.ws, databases.CreateRequest{Name: name, Engine: apitypes.Postgres, Size: smallest(), Mode: databases.ModeDurable})
		if err != nil {
			t.Fatal(err)
		}
		dbtest.Exec(t, f.pool, "update databases set name = $2 where id = $1", uuid.UUID(made.ID), rival)
	}
	err := pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
		for _, name := range rivals {
			if err := f.secrets.SetDatabaseSecret(ctx, tx, f.ws, name, "another database's URL"); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := f.databases.Update(ctx, f.ws, orders.ID, databases.UpdateRequest{Public: &yes}); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("opening a public address whose secret another database's URL is in = %v, want a conflict", err)
	}
	if got := f.get(orders.ID); got.Public || got.PublicHost != nil {
		t.Fatalf("the refused database is %+v, want it not public", got)
	}
	if _, err := f.databases.Delete(ctx, f.ws, orders.ID, false); err != nil {
		t.Fatal(err)
	}
	for name, value := range f.secretValues(rivals...) {
		if value != "another database's URL" {
			t.Errorf("deleting the database changed the secret %s, which another database's URL is in", name)
		}
	}
}
