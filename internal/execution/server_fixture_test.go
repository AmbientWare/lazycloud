package execution

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

type releaseFixture struct {
	workspace              identity.WorkspaceID
	app, workload, release uuid.UUID
}

func deployedFunction(t *testing.T, pool *pgxpool.Pool, spec string) releaseFixture {
	t.Helper()
	return deployedWorkload(t, pool, "reports", "function", "summarize", spec)
}

func deployedWorkload(t *testing.T, pool *pgxpool.Pool, app, kind, name, spec string) releaseFixture {
	t.Helper()
	var f releaseFixture
	var ws uuid.UUID
	err := pool.QueryRow(t.Context(), `
with ws as (insert into workspaces (name) values ('ws-' || substr(md5(random()::text), 1, 8)) returning id),
     app as (insert into apps (workspace_id, name, state) select id, $1, 'active' from ws returning id),
     wl as (insert into workloads (app_id, kind, name, desired_state) select id, $2, $3, 'active' from app returning id),
     rel as (insert into releases (workload_id, version, spec, spec_digest, source_sha256)
             select id, 1, '{"resources": {"cpu_millis": 1000, "memory_mib": 512}}'::jsonb || $4::jsonb,
                    sha256('spec'), sha256('src') from wl returning id)
select ws.id, app.id, wl.id, rel.id from ws, app, wl, rel`, app, kind, name, spec).Scan(&ws, &f.app, &f.workload, &f.release)
	if err != nil {
		t.Fatalf("insert %s: %v", kind, err)
	}
	f.workspace = identity.WorkspaceID(ws)
	dbtest.OwnWorkspaces(t, pool)
	dbtest.Exec(t, pool, "update workloads set active_release_id = $1, next_version = 2 where id = $2", f.release, f.workload)
	return f
}

func newHost(t *testing.T, pool *pgxpool.Pool) uuid.UUID {
	t.Helper()
	return dbtest.NewHost(t, pool, 64000, 1<<36)
}

func placedContainer(t *testing.T, pool *pgxpool.Pool, f releaseFixture, state ContainerState, slots int) (compute.HostID, ContainerID) {
	t.Helper()
	host := newHost(t, pool)
	container := dbtest.One[uuid.UUID](t, pool, `
insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes, assigned_at)
values ($1, $2, $3, $4, $5, $6, 1000, 1 << 28, now()) returning id`,
		uuid.UUID(f.workspace), f.release, f.workload, string(state), host, slots)
	return compute.HostID(host), ContainerID(container)
}

func listen(t *testing.T, pool *pgxpool.Pool) *database.Listener {
	t.Helper()
	return dbtest.NewListener(t, pool, database.ChannelHost, database.ChannelTask, database.ChannelTaskFinished, database.ChannelClaim, database.ChannelLogs)
}

func jsonInputs(n int) []TaskInput {
	inputs := make([]TaskInput, n)
	for i := range inputs {
		inputs[i] = TaskInput{Arguments: []byte(`{"args": [1], "kwargs": {}}`)}
	}
	return inputs
}

func submit(t *testing.T, e *Execution, f releaseFixture, n int) []Task {
	t.Helper()
	return submitInputs(t, e, f, jsonInputs(n)...)
}

func submitInputs(t *testing.T, e *Execution, f releaseFixture, inputs ...TaskInput) []Task {
	t.Helper()
	tasks, err := e.Submit(t.Context(), SubmitRequest{Workspace: f.workspace, App: "reports", Function: "summarize", Inputs: inputs})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	return tasks
}

func status(t *testing.T, pool *pgxpool.Pool, task TaskID) TaskStatus {
	t.Helper()
	s := dbtest.One[string](t, pool, "select status from tasks where id = $1", uuid.UUID(task))
	return TaskStatus(s)
}

func failureKind(t *testing.T, pool *pgxpool.Pool, task TaskID) FailureKind {
	t.Helper()
	kind := dbtest.One[string](t, pool, "select coalesce(failure->>'kind', '') from tasks where id = $1", uuid.UUID(task))
	return FailureKind(kind)
}

type statements struct {
	n    atomic.Int64
	done chan struct{}
}

func (*statements) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}

func (s *statements) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
	s.n.Add(1)
	select {
	case s.done <- struct{}{}:
	default:
	}
}

func (s *statements) take() int64 { return s.n.Swap(0) }

func (s *statements) await(t *testing.T, n int64) {
	t.Helper()
	for s.n.Load() < n {
		select {
		case <-s.done:
		case <-time.After(testkit.WaitLimit):
			t.Fatalf("%d of %d statements finished", s.n.Load(), n)
		}
	}
}

func countedExecution(t *testing.T, pool *pgxpool.Pool) (*Execution, *statements) {
	t.Helper()
	counter := &statements{done: make(chan struct{}, 1)}
	return NewExecution(dbtest.Traced(t, pool, counter)), counter
}

const untilWoken = 2 * testkit.WaitLimit

// afterFirstPass starts call and returns once it has read as much as probe
// does and waits. call's context ends before untilWoken does, so a wait
// nothing wakes returns what it first read.
func afterFirstPass[T any](t *testing.T, pool *pgxpool.Pool, probe func(*Execution), call func(context.Context, *Execution) T) <-chan T {
	t.Helper()
	e, counter := countedExecution(t, pool)
	probe(e)
	pass := counter.take()
	out := make(chan T, 1)
	go func() {
		ctx, cancel := context.WithTimeout(t.Context(), testkit.WaitLimit)
		defer cancel()
		out <- call(ctx, e)
	}()
	counter.await(t, pass)
	return out
}

func notifications(t *testing.T, pool *pgxpool.Pool, channel database.Channel) func() []string {
	t.Helper()
	next := dbtest.Listen(t, pool, channel)
	return func() []string {
		t.Helper()
		// Notifications arrive in commit order, so a later commit's marks
		// the end of what came before.
		end := uuid.NewString()
		dbtest.Exec(t, pool, "select pg_notify($1, $2)", string(channel), end)
		var got []string
		for {
			n := next()
			if n.Payload == end {
				return got
			}
			got = append(got, n.Payload)
		}
	}
}
