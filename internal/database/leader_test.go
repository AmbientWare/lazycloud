package database_test

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

type candidate struct {
	leading atomic.Bool
	lost    atomic.Int32
	stop    context.CancelFunc
}

func TestLeadElectsOneAndHandsOver(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	const check, retry = 20 * time.Millisecond, 20 * time.Millisecond
	var wg sync.WaitGroup
	defer wg.Wait()
	candidates := make([]*candidate, 2)
	for n := range candidates {
		ctx, cancel := context.WithCancel(t.Context())
		c := &candidate{stop: cancel}
		candidates[n] = c
		leading := func(leads bool) {
			c.leading.Store(leads)
			if !leads {
				c.lost.Add(1)
			}
		}
		wg.Go(func() {
			if err := database.Lead(ctx, pool, "test_leader", check, retry, leading, logger); err != nil {
				t.Error(err)
			}
		})
		defer cancel()
	}
	leader := func(step string, done func(int) bool) int {
		t.Helper()
		leaders := testkit.Await(t, step, func() ([]int, bool) {
			var out []int
			for n, c := range candidates {
				if c.leading.Load() {
					out = append(out, n)
				}
			}
			return out, len(out) == 1 && done(out[0])
		})
		return leaders[0]
	}

	first := leader("one candidate leads", func(int) bool { return true })

	if _, err := pool.Exec(t.Context(), `select pg_terminate_backend(l.pid) from pg_locks l
		join pg_database d on d.oid = l.database
		where l.locktype = 'advisory' and l.granted and l.pid <> pg_backend_pid()
		  and d.datname = current_database()`); err != nil {
		t.Fatal(err)
	}
	// Either candidate may win the lock the ended session released.
	next := leader("the leader whose session ended steps down and one candidate leads", func(int) bool {
		return candidates[first].lost.Load() > 0
	})

	candidates[next].stop()
	leader("the other candidate leads after the leader stopped", func(n int) bool { return n != next })
}

// Names and markers cover both signs of the 64-bit key, whose high half
// pg_locks keeps apart.
func TestLeaderCheckSeesOnlyItsOwnSessionsLock(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := dbtest.New(t)
	acquire := func() *pgxpool.Conn {
		t.Helper()
		conn, err := pool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(conn.Release)
		return conn
	}
	holds := func(conn *pgxpool.Conn, name string, marker int64) bool {
		t.Helper()
		held, err := database.HoldsLead(ctx, conn.Conn(), name, marker)
		if err != nil {
			t.Fatal(err)
		}
		return held
	}
	leader, other := acquire(), acquire()
	const leaderMarker, otherMarker = int64(-7_000_000_000_000_000_001), int64(42)
	for conn, marker := range map[*pgxpool.Conn]int64{leader: leaderMarker, other: otherMarker} {
		if _, err := conn.Exec(ctx, "select pg_advisory_lock($1)", marker); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"scheduler_leader", "test_leader"} {
		var key int64
		if err := leader.QueryRow(ctx, "select hashtextextended($1, 0)", name).Scan(&key); err != nil {
			t.Fatal(err)
		}
		if _, err := leader.Exec(ctx, "select pg_advisory_lock(hashtextextended($1, 0))", name); err != nil {
			t.Fatal(err)
		}
		if !holds(leader, name, leaderMarker) || holds(other, name, otherMarker) || holds(leader, name+"_other", leaderMarker) {
			t.Fatalf("%s (key %d): the check must see the lock in the holding session only", name, key)
		}
		if _, err := leader.Exec(ctx, "select pg_advisory_unlock(hashtextextended($1, 0))", name); err != nil {
			t.Fatal(err)
		}
		if holds(leader, name, leaderMarker) {
			t.Fatalf("%s: the check sees a released lock", name)
		}
	}
}
