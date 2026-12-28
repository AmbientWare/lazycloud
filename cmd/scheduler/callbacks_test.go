package main

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

// An idle scheduler delivers a callback as soon as one is queued, though
// with no live work its delivery loop would otherwise wait for the safety
// tick, which here is longer than the test waits.
func TestQueuedCallbacksWakeAnIdleScheduler(t *testing.T) {
	pool := dbtest.New(t)
	schedulerEnv(t, pool)
	release := holdLeadership(t, pool)
	t.Setenv("LAZYCLOUD_CALLBACK_ALLOW_PRIVATE", "1")
	var delivered atomic.Bool
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		delivered.Store(true)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(receiver.Close)
	health, scrape := testkit.FreeAddr(t), testkit.FreeAddr(t)
	t.Setenv("LAZYCLOUD_HEALTH_ADDR", health)
	t.Setenv("LAZYCLOUD_METRICS_ADDR", scrape)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ticks := testTicks()
	ticks.safety = 2 * testkit.WaitLimit
	stopped := runScheduler(ctx, t, ticks)
	waitOK(t, "http://"+health+"/readyz")
	release()
	testkit.Await(t, "every loop finishes its first pass and the one it runs on leading", func() (map[string]int, bool) {
		counts := passes(t, "http://"+scrape+"/metrics")
		return counts, len(counts) > 0 && slices.Min(slices.Collect(maps.Values(counts))) >= 2
	})

	err := pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), `
with ws as (insert into workspaces (name) values ('callbacks') returning id),
     app as (insert into apps (workspace_id, name, state) select id, 'app', 'active' from ws returning id, workspace_id),
     wl as (insert into workloads (app_id, kind, name, desired_state) select id, 'function', 'f', 'active' from app returning id),
     rel as (insert into releases (workload_id, version, spec, spec_digest, source_sha256)
             select id, 1, jsonb_build_object('callback_url', $1::text), sha256('spec'), sha256('src') from wl returning id, workload_id),
     task as (insert into tasks (workspace_id, workload_id, release_id, status, attempt_count, max_attempts, finished_at)
              select app.workspace_id, rel.workload_id, rel.id, 'succeeded', 1, 1, now() from app, rel returning id, workspace_id)
insert into task_callbacks (task_id, workspace_id, url, event, attempt, max_attempts)
select id, workspace_id, $1, 'succeeded', 1, 1 from task`, receiver.URL+"/hook"); err != nil {
			return err
		}
		return database.Notify(t.Context(), tx, database.ChannelCallback, "")
	})
	if err != nil {
		t.Fatal(err)
	}
	testkit.Eventually(t, "the idle scheduler delivers the queued callback", delivered.Load)
	cancel()
	stopped()
}
