package execution

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

func TestAStoppedPlatformStopsAndRefusesEverythingOnItsFleetButDatabases(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	host := newHost(t, pool)
	stateOf := func(container uuid.UUID) ContainerState {
		return ContainerState(dbtest.One[string](t, pool, "select state from containers where id = $1", container))
	}

	f := deployedFunction(t, pool, `{"max_pending_tasks": 100}`)
	busy := readyContainer(t, pool, f, host, 0)
	attempt := attemptOn(t, pool, f, busy, 0)
	dbtest.Exec(t, pool, "update tasks set preemptions = $1 where id = (select task_id from attempts where id = $2)", MaxPreemptions-1, attempt)
	finishing := readyContainer(t, pool, f, host, 0)
	finishingAttempt := attemptOn(t, pool, f, finishing, 0)
	dbtest.Exec(t, pool, "update containers set state = 'draining', drain_started_at = now() where id = $1", finishing)
	build := dbtest.One[uuid.UUID](t, pool, `
with image as (
    insert into images (digest, id, dockerfile, python_version, architecture)
    values (sha256('stopped'), 'img_' || left(encode(sha256('stopped'), 'hex'), 24), 'FROM x', '3.12', 'amd64') returning digest
), build as (
    insert into image_builds (image_digest, state, workspace_id, deadline_at)
    select digest, 'building', $1, now() + interval '1 hour' from image returning id
)
insert into containers (workspace_id, image_build_id, state, slots, cpu_millis, memory_bytes)
select $1, id, 'pending', 1, 1000, 1 << 30 from build returning id`, uuid.UUID(f.workspace))
	joined := readyContainer(t, pool, deployedWorkload(t, pool, "lab", "function", "train", `{"placement": {"machine": "lab-1"}}`), host, 0)
	db := deployedDatabase(t, pool, false)
	dbHost, engine := db.ready(t, e)

	dbtest.Exec(t, pool, "update fleet_guard set stopped_at = now()")
	if stopped, err := e.StopFleetWork(t.Context()); err != nil || stopped != 3 {
		t.Fatalf("stopped %d containers, %v; want the function's two and the build's", stopped, err)
	}
	for name, c := range map[string]struct {
		id   uuid.UUID
		want ContainerState
	}{
		"function": {busy, ContainerDraining}, "build": {build, ContainerStopped},
		"joined machine's": {joined, ContainerReady}, "database": {uuid.UUID(engine), ContainerReady},
	} {
		if got := stateOf(c.id); got != c.want {
			t.Errorf("the %s container is %s, want %s", name, got, c.want)
		}
	}
	for _, a := range []uuid.UUID{attempt, finishingAttempt} {
		if got := dbtest.One[string](t, pool, "select t.status from tasks t join attempts a on a.task_id = t.id where a.id = $1", a); got != string(TaskQueued) {
			t.Errorf("an interrupted task is %s, want queued to run after the stop", got)
		}
	}

	for _, c := range []uuid.UUID{busy, finishing} {
		exited(t, e, host, ContainerID(c), ContainerExit{Reason: StopRequested})
	}
	if created := plan(t, e).Created; created != 0 {
		t.Errorf("planning started %d containers on a stopped platform", created)
	}
	_, err := e.Submit(t.Context(), SubmitRequest{Workspace: f.workspace, App: "reports", Function: "summarize",
		Inputs: []TaskInput{{Payload: Payload{Encoding: EncodingJSON, Data: []byte("[1]")}}}})
	if apitypes.CodeOf(err) != apitypes.Unavailable {
		t.Errorf("a submit to a stopped platform got %v, want unavailable", err)
	}
	admitDatabase := func(req billing.DatabaseRequest) error {
		return pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error { return billing.AdmitDatabase(t.Context(), tx, req) })
	}
	if err := admitDatabase(billing.DatabaseRequest{Workspace: uuid.UUID(f.workspace)}); apitypes.CodeOf(err) != apitypes.Unavailable {
		t.Errorf("a new database on a stopped platform got %v, want unavailable", err)
	}
	if err := admitDatabase(billing.DatabaseRequest{Workspace: uuid.UUID(f.workspace), Database: new(uuid.New()), VolumeGiB: new(int64(1))}); err != nil {
		t.Errorf("a full database volume could not grow on a stopped platform: %v", err)
	}
	exited(t, e, dbHost, engine, ContainerExit{Reason: StopHostLost})
	if created := planPods(t, e).Created; created != 1 {
		t.Errorf("planning started %d containers for a database that lost its host, want 1", created)
	}

	dbtest.Exec(t, pool, "update fleet_guard set stopped_at = null")
	if created := plan(t, e).Created; created == 0 {
		t.Error("the interrupted tasks got no container once the platform resumed")
	}
}
