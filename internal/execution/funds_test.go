package execution

import (
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

func unwaive(t *testing.T, pool *pgxpool.Pool, f releaseFixture, balance int64) {
	t.Helper()
	dbtest.Exec(t, pool, `
with owner as (select user_id from workspace_members where workspace_id = $1 and role = 'owner'),
     account as (update billing_accounts set complimentary_since = null where user_id in (select user_id from owner))
update billing_balances set balance_nanos = $2, due = false, recheck_at = now() + interval '1 day'
where user_id in (select user_id from owner)`, f.workspace, balance)
}

func noCardContainerLimit(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	catalog, err := billing.NewBilling(pool, billing.Config{}, slog.New(slog.DiscardHandler)).Catalog(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return catalog.NoPaymentMethod.MaxConcurrentCpuContainers
}

func busyAccount(t *testing.T, pool *pgxpool.Pool, workspace identity.WorkspaceID, n int) {
	t.Helper()
	dbtest.Exec(t, pool, `
with ws as (insert into workspaces (id, name) values ($1, 'other') returning id),
     m as (insert into workspace_members (workspace_id, user_id, role)
           select ws.id, o.user_id, 'owner' from ws, workspace_members o where o.workspace_id = $2 and o.role = 'owner'),
     app as (insert into apps (workspace_id, name, state) select id, 'busy', 'active' from ws returning id),
     wl as (insert into workloads (app_id, kind, name, desired_state) select id, 'function', 'f', 'active' from app returning id),
     rel as (insert into releases (workload_id, version, spec, spec_digest, source_sha256)
             select id, 1, '{}'::jsonb, sha256('busy'), sha256('src') from wl returning id, workload_id)
insert into containers (workspace_id, release_id, workload_id, state, slots, cpu_millis, memory_bytes)
select ws.id, rel.id, rel.workload_id, 'pending', 1, 1000, 1 << 29 from ws, rel, generate_series(1, $3)`,
		uuid.New(), uuid.UUID(workspace), n)
}

func TestPlanningStartsWhatTheAccountMayRun(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	limit := noCardContainerLimit(t, pool)
	f := deployedFunction(t, pool, fmt.Sprintf(`{"autoscaler": {"max_containers": %d}}`, 4*limit))
	unwaive(t, pool, f, billing.NanosPerUSD)
	queueTasks(t, pool, f, 4*limit, 0)

	plan(t, e)
	if got := containerStates(t, pool, f.release)[ContainerPending]; got != limit {
		t.Fatalf("planning started %d containers, want the no-card limit of %d", got, limit)
	}
	dbtest.Exec(t, pool, "update containers set state = 'stopped', stopped_at = now(), stop_reason = 'stopped' where release_id = $1", f.release)
	unwaive(t, pool, f, 0)
	if result := plan(t, e); result.Created != 0 {
		t.Fatalf("planning started %d containers without credit", result.Created)
	}

	pod := deployedPod(t, pool, "devbox", 600)
	dbtest.Exec(t, pool, "update billing_accounts set status = 'past_due', complimentary_since = null")
	if _, err := e.WakePod(t.Context(), pod.workspace, pod.workload); err != nil {
		t.Fatal(err)
	}
	planPods(t, e)
	view, err := e.PodView(t.Context(), pod.workspace, pod.workload, func(apitypes.WorkloadSpec) (bool, error) { return false, nil })
	if states := containerStates(t, pool, pod.release); err != nil || len(states) != 0 || view.Phase != apitypes.DevboxPhaseFailed {
		t.Fatalf("a woken pod of a past-due account has containers %v in phase %s, %v; want none and failed", states, view.Phase, err)
	}
}

func TestPlanningRecordsWhatBillingPrices(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedFunction(t, pool, `{"resources": {"cpu_millis": 1000, "memory_mib": 512, "gpu": ["L4"]},
		"placement": {"region": "us-east", "preemptible": false}}`)
	queueTasks(t, pool, f, 1, 0)
	plan(t, e)
	var cards int
	var class string
	if err := pool.QueryRow(t.Context(), "select gpu_count, rate_class from containers where release_id = $1", f.release).Scan(&cards, &class); err != nil {
		t.Fatal(err)
	}
	if cards != 1 || class != "pinned_non_preemptible" {
		t.Fatalf("container holds %d GPUs at %s", cards, class)
	}
}

func TestSubmitNeedsCreditAndRoomForColdWork(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedFunction(t, pool, `{"runtime": "python", "handler": "reports:summarize", "max_pending_tasks": 100,
		"resources": {"cpu_millis": 1000, "memory_mib": 512}}`)
	submit := func() error {
		_, err := e.Submit(t.Context(), SubmitRequest{Workspace: f.workspace, App: "reports", Function: "summarize",
			Inputs: []TaskInput{{Payload: Payload{Encoding: EncodingJSON, Data: []byte("[1]")}}}})
		return err
	}
	unwaive(t, pool, f, 0)
	if err := submit(); apitypes.CodeOf(err) != apitypes.PaymentRequired {
		t.Fatalf("submit without credit: %v", err)
	}
	unwaive(t, pool, f, billing.NanosPerUSD)
	busyAccount(t, pool, f.workspace, noCardContainerLimit(t, pool))
	if err := submit(); apitypes.CodeOf(err) != apitypes.LimitReached {
		t.Fatalf("cold submit at the limit: %v", err)
	}
	placedContainer(t, pool, f, ContainerReady, 1)
	if err := submit(); err != nil {
		t.Fatalf("warm submit at the limit: %v", err)
	}
}

func TestUnfundedAccountsStopTheirContainers(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedFunction(t, pool, `{"retry_policy": {"max_attempts": 3}}`)
	unwaive(t, pool, f, billing.NanosPerUSD)
	host := newHost(t, pool)
	container := readyContainer(t, pool, f, host, 0)
	attempt := attemptOn(t, pool, f, container, 0)
	dbtest.Exec(t, pool, "update tasks set max_attempts = 3 where id = (select task_id from attempts where id = $1)", attempt)
	dbtest.Exec(t, pool, `insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes, assigned_at, ready_at)
		select $1, $2, (select workload_id from releases where id = $2), case when n = 0 then 'draining' else 'ready' end, $3, 1, 1000, 1 << 29, now(), now()
		from generate_series(0, $4) n`, f.workspace, f.release, host, unfundedBatch)

	dbtest.Exec(t, pool, `update billing_balances set balance_nanos = 0, live_containers = 1
		where user_id = (select user_id from workspace_members where workspace_id = $1 and role = 'owner')`, f.workspace)
	b := billing.NewBilling(pool, billing.Config{}, slog.New(slog.DiscardHandler))
	unfunded, err := b.UnfundedAccounts(t.Context())
	if err != nil || len(unfunded) != 1 || len(unfunded[0].Workspaces) != 1 {
		t.Fatalf("unfunded accounts %+v, %v", unfunded, err)
	}
	stopped, err := e.StopUnfunded(t.Context(), identity.WorkspaceID(unfunded[0].Workspaces[0]), unfunded[0].Reason)
	if err != nil || stopped != unfundedBatch+1 {
		t.Fatalf("stopped %d: %v, want %d", stopped, err, unfundedBatch+1)
	}
	if states := containerStates(t, pool, f.release); states[ContainerReady] != 0 || states[ContainerDraining] != unfundedBatch+2 {
		t.Fatalf("states %v", states)
	}
	var attemptState string
	if err := pool.QueryRow(t.Context(), "select state from attempts where id = $1", attempt).Scan(&attemptState); err != nil || attemptState != string(AttemptLost) {
		t.Fatalf("attempt %s: %v", attemptState, err)
	}
	var status string
	var failure Failure
	if err := pool.QueryRow(t.Context(), "select t.status, t.failure from tasks t join attempts a on a.task_id = t.id where a.id = $1", attempt).
		Scan(&status, &failure); err != nil || status != string(TaskFailed) || failure.Kind != FailureUnfunded ||
		!strings.Contains(failure.Message, unfunded[0].Reason) {
		t.Fatalf("the task is %s with %+v (%v); want it failed for %q", status, failure, err, unfunded[0].Reason)
	}
	exited(t, e, host, ContainerID(container), ContainerExit{Reason: StopRequested, Message: "container exited with code 0"})
	record, err := e.GetContainer(t.Context(), f.workspace, ContainerID(container))
	if err != nil || record.StopReason == nil || *record.StopReason != StopRequested || record.ExitMessage == nil || *record.ExitMessage != unfunded[0].Reason {
		t.Fatalf("the stopped container records %+v, %v; want it stopped for %q", record, err, unfunded[0].Reason)
	}
}
