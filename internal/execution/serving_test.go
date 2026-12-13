package execution

import (
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

func TestOnlyTheActiveReleaseKeepsAContainerWarm(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	replaced := deployedWorkload(t, pool, "shop", "endpoint", "web", `{"kind": "endpoint", "http": {}, "keep_warm_seconds": 300}`)
	active := newVersion(t, pool, replaced, `{"kind": "endpoint", "http": {}, "keep_warm_seconds": 300}`)
	dbtest.Exec(t, pool, "update workloads set active_release_id = $1 where id = $2", active.release, active.workload)
	host := newHost(t, pool)
	old, current := readyContainer(t, pool, replaced, host, time.Minute), readyContainer(t, pool, active, host, time.Minute)

	keptWarm := []EndpointLoad{{Release: replaced.release, WindowPeak: 1}, {Release: active.release, WindowPeak: 1}}
	if err := e.PublishEndpointLoads(t.Context(), uuid.New(), keptWarm, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := e.PlanServing(t.Context(), slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	if state := containerState(t, pool, old); state != ContainerDraining {
		t.Fatalf("the replaced release's container with no request on it is %s; want it draining, not kept for keep_warm", state)
	}
	if state := containerState(t, pool, current); state != ContainerReady {
		t.Fatalf("the active release's container within its keep-warm window is %s; want ready", state)
	}
}

func TestReadyContainersHoldDeployedReleasesThenPreviews(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	deployed := deployedWorkload(t, pool, "shop", "endpoint", "web", `{"kind": "endpoint", "http": {}}`)
	unversioned := func(digest string) releaseFixture {
		f := deployed
		f.release = dbtest.One[uuid.UUID](t, pool, `
insert into releases (workload_id, spec, spec_digest, source_sha256)
select workload_id, spec, sha256($2::bytea), source_sha256 from releases where id = $1 returning id`, deployed.release, digest)
		return f
	}
	preview, workingTree := unversioned("preview"), unversioned("working tree")
	dbtest.Exec(t, pool, `
with u as (insert into users (email) values ('previewer@example.com') returning id)
insert into previews (release_id, workspace_id, user_id, kind, lease_expires_at)
select $1, $2, u.id, 'endpoint', now() + interval '1 minute' from u`,
		preview.release, deployed.workspace)
	host := newHost(t, pool)
	for _, f := range []releaseFixture{preview, workingTree, deployed} {
		readyContainer(t, pool, f, host, time.Minute)
	}

	ready, err := e.ReadyContainers(t.Context(), deployed.workload)
	if err != nil {
		t.Fatal(err)
	}
	var got []uuid.UUID
	for _, c := range ready {
		got = append(got, c.Release)
	}
	if len(got) != 2 || got[0] != deployed.release || got[1] != preview.release || ready[1].Version != 0 {
		t.Fatalf("ready containers of releases %v; want the deployed release %s then the preview %s", got, deployed.release, preview.release)
	}
}

func TestPendingDemandCannotStartAReleaseAfterItsImageIsDeleted(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	old := deployedWorkload(t, pool, "shop", "endpoint", "web", `{"kind":"endpoint","image":{"image_id":"img_deleted"}}`)
	active := newVersion(t, pool, old, `{"kind":"endpoint"}`)
	dbtest.Exec(t, pool, "update workloads set active_release_id = $1 where id = $2", active.release, active.workload)
	loads := []EndpointLoad{{Release: old.release, Waiting: 1}, {Release: active.release, Waiting: 1}}
	if err := e.PublishEndpointLoads(t.Context(), uuid.New(), loads, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := e.PlanServing(t.Context(), slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	if got := dbtest.One[[]uuid.UUID](t, pool, "select array_agg(release_id) from containers"); len(got) != 1 || got[0] != active.release {
		t.Fatalf("started releases %v, want only %s", got, active.release)
	}
}
