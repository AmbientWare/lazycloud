package execution

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

// A release that stops starting announces workload.failed once, and the
// queued tasks it fails announce task.failed, to the app's webhooks.
func TestAReleaseThatStopsStartingAnnouncesItOnce(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedFunction(t, pool, `{"resources": {"cpu_millis": 500, "memory_mib": 256}, "max_pending_tasks": 10}`)
	dbtest.Exec(t, pool, `insert into webhooks (workspace_id, apps, url, events)
values ($1, array['reports'], 'https://example.com/hook', array['task.failed', 'workload.failed'])`, uuid.UUID(f.workspace))
	task := submit(t, e, f, 1)[0]

	for range StartFailureLimit + 1 {
		host, container := placedContainer(t, pool, f, ContainerStarting, 1)
		exited(t, e, uuid.UUID(host), container, ContainerExit{Reason: StopCrashed, Message: "exit code 1"})
	}

	type delivery struct {
		Event string
		Data  map[string]any
	}
	got := dbtest.One[[]delivery](t, pool, "select jsonb_agg(jsonb_build_object('Event', event, 'Data', data) order by id) from webhook_deliveries")
	if len(got) != 2 || got[0].Event != "workload.failed" || got[1].Event != "task.failed" {
		t.Fatalf("deliveries %+v, want one workload.failed and one task.failed", got)
	}
	if got[0].Data["reason"] != string(StopStartFailed) || got[0].Data["message"] != "exit code 1" || got[0].Data["app"] != "reports" {
		t.Fatalf("workload.failed data %v", got[0].Data)
	}
	if got[1].Data["task_id"] != uuid.UUID(task.ID).String() || got[1].Data["status"] != "failed" {
		t.Fatalf("task.failed data %v", got[1].Data)
	}
	finished := dbtest.One[time.Time](t, pool, "select finished_at from tasks where id = $1", uuid.UUID(task.ID))
	if want := finished.UTC().Format(time.RFC3339Nano); got[1].Data["finished_at"] != want {
		t.Fatalf("task.failed finished_at %v; want %s, as the delivery writes its created_at", got[1].Data["finished_at"], want)
	}
}
