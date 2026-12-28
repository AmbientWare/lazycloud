package control

import (
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/execution"
)

func TestResumeAndUnchangedRedeployRestartAStoppedRelease(t *testing.T) {
	t.Parallel()
	pool, ws := fixture(t)
	c := NewControl(pool)
	e := execution.NewExecution(pool)
	spec := function("summarize")
	spec.Autoscaler = &apitypes.Autoscaler{MinContainers: new(1)}
	release := deploy(t, c, ws, false, spec).Releases[0].Id
	started := func() int {
		t.Helper()
		result, err := e.Plan(t.Context(), slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		return result.Created
	}
	if n := started(); n != 1 {
		t.Fatalf("a warm minimum of 1 started %d containers", n)
	}
	stopStarting(t, pool, release)
	if n := started(); n != 0 {
		t.Fatalf("a release at the start failure limit started %d containers", n)
	}

	if _, err := c.PauseApp(t.Context(), ws, "reports"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ResumeApp(t.Context(), ws, "reports"); err != nil {
		t.Fatal(err)
	}
	if n := started(); n != 1 {
		t.Fatalf("after a resume the release started %d containers, want 1", n)
	}

	stopStarting(t, pool, release)
	if again := deploy(t, c, ws, false, spec).Releases[0].Id; again != release {
		t.Fatalf("an unchanged redeploy made release %s, want %s reused", again, release)
	}
	if n := started(); n != 1 {
		t.Fatalf("after an unchanged redeploy the release started %d containers, want 1", n)
	}
}

func TestARedeployReplacesContainersHoldingOldSecrets(t *testing.T) {
	t.Parallel()
	pool, ws := fixture(t)
	c := NewControl(pool)
	dbtest.Exec(t, pool, `insert into secrets (workspace_id, name, key_id, wrapped_key, nonce, ciphertext, updated_at)
values ($1, 'API_KEY', 'k', '\x00', '\x000000000000000000000000', '\x00', now() - interval '1 hour')`, uuid.UUID(ws))
	spec := function("summarize")
	spec.Secrets = &[]string{"API_KEY"}
	release := deploy(t, c, ws, false, spec).Releases[0].Id
	host := dbtest.NewHost(t, pool, 64000, 1<<36)
	container := func(purpose string) uuid.UUID {
		return dbtest.One[uuid.UUID](t, pool, `
insert into containers (workspace_id, release_id, workload_id, purpose, state, host_id, slots, cpu_millis, memory_bytes, assigned_at)
select $1, id, workload_id, $4, 'ready', $3, 1, 1000, 1 << 29, now() from releases where id = $2 returning id`, uuid.UUID(ws), release, host, purpose)
	}
	serving, shell := container("serve"), container("shell")
	for _, step := range []struct {
		name, change, want string
	}{
		{"with the secret unchanged", "", "ready"},
		{"after the secret changed", "update secrets set updated_at = now()", "draining"},
	} {
		if step.change != "" {
			dbtest.Exec(t, pool, step.change)
		}
		if again := deploy(t, c, ws, false, spec).Releases[0].Id; again != release {
			t.Fatalf("a redeploy %s made release %s, want %s reused", step.name, again, release)
		}
		if state := dbtest.One[string](t, pool, "select state from containers where id = $1", serving); state != step.want {
			t.Errorf("a redeploy %s left the container %s, want %s", step.name, state, step.want)
		}
		if state := dbtest.One[string](t, pool, "select state from containers where id = $1", shell); state != "ready" {
			t.Errorf("a redeploy %s left the open shell %s", step.name, state)
		}
	}
}

func stopStarting(t *testing.T, pool *pgxpool.Pool, release uuid.UUID) {
	t.Helper()
	dbtest.Exec(t, pool, `
with live as (
    update containers set state = 'stopped', stop_reason = 'start_failed', exit_message = 'pull image: not found',
           stopped_at = now() - interval '1 hour'
    where release_id = $1 and state <> 'stopped'
)
update releases set start_failures = 100 where id = $1`, release)
}
