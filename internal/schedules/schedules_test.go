package schedules_test

import (
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/control"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/schedules"
)

var source = strings.Repeat("ab", 32)

type fixture struct {
	pool      *pgxpool.Pool
	workspace identity.WorkspaceID
	control   *control.Control
	schedules *schedules.Schedules
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	pool := dbtest.New(t)
	var ws uuid.UUID
	err := pool.QueryRow(t.Context(), `
with ws as (insert into workspaces (name) values ('ws') returning id),
     src as (insert into source_objects (workspace_id, sha256, size_bytes) select id, decode($1, 'hex'), 10 from ws)
select id from ws`, source).Scan(&ws)
	if err != nil {
		t.Fatal(err)
	}
	dbtest.OwnWorkspaces(t, pool)
	return fixture{
		pool: pool, workspace: identity.WorkspaceID(ws), control: control.NewControl(pool),
		schedules: schedules.NewSchedules(pool, execution.NewExecution(pool)),
	}
}

func (f fixture) deploy(t *testing.T, cron *string, maxPending int) {
	t.Helper()
	spec := apitypes.WorkloadSpec{
		Kind: apitypes.WorkloadKindFunction, Name: "nightly", Runtime: new(apitypes.Python), Handler: new("app:nightly"), Source: apitypes.SourceRef{Sha256: source},
		Image:     apitypes.ImageSpec{PythonVersion: new(apitypes.N312)},
		Resources: apitypes.Resources{CpuMillis: 1000, MemoryMib: 512},
		Cron:      cron, MaxPendingTasks: &maxPending,
	}
	if _, err := f.control.Deploy(t.Context(), f.workspace, "reports", apitypes.DeploymentRequest{Workloads: []apitypes.WorkloadSpec{spec}}); err != nil {
		t.Fatal(err)
	}
}

func (f fixture) schedule(t *testing.T) *schedules.Schedule {
	t.Helper()
	s, err := f.schedules.ForFunction(t.Context(), f.workspace, "reports", "nightly")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// due makes the schedule due `ago` before the database's now and returns that
// time. Fire judges due times by the database clock.
func (f fixture) due(t *testing.T, ago time.Duration) time.Time {
	t.Helper()
	var at time.Time
	err := f.pool.QueryRow(t.Context(),
		"update schedules set next_fire_at = date_trunc('minute', now() - $1::interval) returning next_fire_at", ago).Scan(&at)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

func (f fixture) fire(t *testing.T) {
	t.Helper()
	if err := f.schedules.Fire(t.Context(), slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
}

func (f fixture) scheduledTasks(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.pool.QueryRow(t.Context(), "select count(*) from tasks where scheduled_for is not null").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestDeployNormalizesAndReplacesTheSchedule(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.deploy(t, new("Every 5m"), 10)
	first := f.schedule(t)
	if first == nil || first.Expression != "*/5 * * * *" || first.NextRunAt.Minute()%5 != 0 {
		t.Fatalf("schedule after deploy: %+v", first)
	}

	f.deploy(t, new("@hourly"), 10)
	if s := f.schedule(t); s.Expression != "@hourly" || s.NextRunAt.Minute() != 0 {
		t.Fatalf("replaced schedule: %+v", s)
	}
	f.deploy(t, nil, 10)
	if s := f.schedule(t); s != nil {
		t.Fatalf("schedule after removing cron: %+v", s)
	}

	id, err := f.control.FindWorkload(t.Context(), f.workspace, control.WorkloadRef{App: "reports", Kind: apitypes.WorkloadKindFunction, Name: "nightly"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.control.StartWorkload(t.Context(), execution.CallerUser, f.workspace, id, new(2)); err != nil {
		t.Fatal(err)
	}
	if s := f.schedule(t); s == nil || s.Expression != "@hourly" {
		t.Fatalf("schedule after rollback: %+v", s)
	}

	_, err = f.control.Deploy(t.Context(), f.workspace, "reports", apitypes.DeploymentRequest{Workloads: []apitypes.WorkloadSpec{{
		Kind: apitypes.WorkloadKindFunction, Name: "bad", Runtime: new(apitypes.Python), Handler: new("app:bad"), Source: apitypes.SourceRef{Sha256: source},
		Image: apitypes.ImageSpec{PythonVersion: new(apitypes.N312)}, Resources: apitypes.Resources{CpuMillis: 1000, MemoryMib: 512},
		Cron: new("every 60m"),
	}}})
	if apitypes.CodeOf(err) != apitypes.InvalidRequest {
		t.Fatalf("invalid cron deploy = %v", err)
	}
}

func TestAScheduleEndsWithItsFunction(t *testing.T) {
	t.Parallel()
	for name, remove := range map[string]func(*testing.T, fixture){
		"pruned and replaced function": func(t *testing.T, f fixture) {
			if _, err := f.control.Deploy(t.Context(), f.workspace, "reports", apitypes.DeploymentRequest{Prune: new(true)}); err != nil {
				t.Fatal(err)
			}
			f.deploy(t, nil, 10)
		},
		"deleted app": func(t *testing.T, f fixture) {
			if _, err := f.control.DeleteApp(t.Context(), f.workspace, "reports"); err != nil {
				t.Fatal(err)
			}
		},
		"deleted function": func(t *testing.T, f fixture) {
			var workload uuid.UUID
			if err := f.pool.QueryRow(t.Context(), "select id from workloads where name = 'nightly'").Scan(&workload); err != nil {
				t.Fatal(err)
			}
			if _, err := f.control.DeleteWorkload(t.Context(), execution.CallerUser, f.workspace, control.WorkloadID(workload)); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.deploy(t, new("* * * * *"), 10)
			f.due(t, time.Minute)
			remove(t, f)
			f.fire(t)
			if _, due, err := f.schedules.NextFire(t.Context()); err != nil || due {
				t.Fatalf("a schedule is still due after its function was deleted (%v)", err)
			}
			if n := f.scheduledTasks(t); n != 0 {
				t.Fatalf("%d scheduled tasks after the delete, want none", n)
			}
		})
	}
}

func TestMissedOccurrencesCollapseIntoOneTask(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.deploy(t, new("every 1m"), 10)
	missed := f.due(t, 10*time.Minute)

	f.fire(t)
	if n := f.scheduledTasks(t); n != 1 {
		t.Fatalf("%d scheduled tasks, want 1", n)
	}
	s := f.schedule(t)
	if s.LastRunAt == nil || !s.LastRunAt.Equal(missed) || s.LastTask == nil || !s.NextRunAt.After(missed.Add(10*time.Minute)) {
		t.Fatalf("schedule after firing: %+v", s)
	}
	var scheduledFor time.Time
	if err := f.pool.QueryRow(t.Context(), "select scheduled_for from tasks where id = $1", *s.LastTask).Scan(&scheduledFor); err != nil {
		t.Fatal(err)
	}
	if !scheduledFor.Equal(missed) {
		t.Fatalf("task scheduled for %s, want %s", scheduledFor, missed)
	}
	f.fire(t)
	if n := f.scheduledTasks(t); n != 1 {
		t.Fatalf("a second pass: %d scheduled tasks, want 1", n)
	}
}

func TestConcurrentSchedulersAdmitAnOccurrenceOnce(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.deploy(t, new("every 1m"), 100)
	f.due(t, time.Minute)

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if err := f.schedules.Fire(t.Context(), slog.New(slog.DiscardHandler)); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := f.scheduledTasks(t); n != 1 {
		t.Fatalf("8 schedulers stored %d tasks, want 1", n)
	}
}

func TestRejectedOccurrencesAdvanceWithTheirReason(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		reject func(*testing.T, fixture)
		tasks  int
	}{
		{name: "full queue", tasks: 1, reject: func(t *testing.T, f fixture) {
			f.due(t, 2*time.Minute)
			f.fire(t)
			if n := f.scheduledTasks(t); n != 1 {
				t.Fatalf("first occurrence: %d scheduled tasks, want 1", n)
			}
		}},
		{name: "paused app", tasks: 0, reject: func(t *testing.T, f fixture) {
			if _, err := f.control.PauseApp(t.Context(), f.workspace, "reports"); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.deploy(t, new("every 1m"), 1)
			tc.reject(t, f)
			due := f.due(t, time.Minute)
			f.fire(t)
			if n := f.scheduledTasks(t); n != tc.tasks {
				t.Fatalf("%d scheduled tasks, want %d", n, tc.tasks)
			}
			s := f.schedule(t)
			if s.LastError == nil || s.LastTask != nil || s.LastRunAt == nil || !s.LastRunAt.Equal(due) || !s.NextRunAt.After(due.Add(time.Minute)) {
				t.Fatalf("rejected occurrence: %+v", s)
			}
		})
	}
}
