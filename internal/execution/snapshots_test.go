package execution

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

func saysItCheckpoints(t *testing.T, pool *pgxpool.Pool, host uuid.UUID, said bool) {
	t.Helper()
	dbtest.Exec(t, pool, "update hosts set checkpoints = $2 where id = $1", host, said)
}

// A checkpoint-enabled release gets one automatic snapshot, of its oldest
// ready container on a host that did not say it cannot checkpoint, and that
// container's host is woken to take it.
func TestAutomaticSnapshotTakesTheOldestReadyContainerOnce(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedFunction(t, pool, `{"checkpoint": {}}`)
	host, cannot := newHost(t, pool), newHost(t, pool)
	saysItCheckpoints(t, pool, cannot, false)
	readyContainer(t, pool, f, cannot, time.Hour)
	oldest := readyContainer(t, pool, f, host, time.Minute)
	readyContainer(t, pool, f, host, time.Second)
	plain := deployedFunction(t, pool, `{}`)
	readyContainer(t, pool, plain, host, time.Minute)

	next := dbtest.Listen(t, pool, database.ChannelHost)
	for range 2 {
		if err := e.TakeAutomaticSnapshots(t.Context(), slog.New(slog.DiscardHandler)); err != nil {
			t.Fatal(err)
		}
	}
	var snapshots int
	var container uuid.UUID
	if err := pool.QueryRow(t.Context(), `
select count(*), min(container_id::text)::uuid from memory_snapshots where automatic and state = 'pending'`).Scan(&snapshots, &container); err != nil {
		t.Fatal(err)
	}
	if snapshots != 1 || container != oldest {
		t.Fatalf("%d pending snapshots of %s, want one of the oldest container %s", snapshots, container, oldest)
	}
	if n := next(); n.Payload != host.String() {
		t.Fatalf("host wake: %v; want lc_host for the container's host", n)
	}
	if n := dbtest.One[int](t, pool, "select count(*) from memory_snapshots where state = 'failed'"); n != 0 {
		t.Fatalf("%d failed snapshots for a release whose snapshot was requested", n)
	}
}

func TestAnAutomaticSnapshotNoHostCanTakeSaysWhyOnce(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedFunction(t, pool, `{"checkpoint": {}}`)
	cannot := newHost(t, pool)
	saysItCheckpoints(t, pool, cannot, false)
	skipped := readyContainer(t, pool, f, cannot, time.Hour)
	var logged bytes.Buffer
	take := func() {
		t.Helper()
		if err := e.TakeAutomaticSnapshots(t.Context(), slog.New(slog.NewTextHandler(&logged, nil))); err != nil {
			t.Fatal(err)
		}
	}
	take()
	take()
	var container uuid.UUID
	var state, failure string
	if err := pool.QueryRow(t.Context(), `
select container_id, state, coalesce(failure, '') from memory_snapshots where automatic`).Scan(&container, &state, &failure); err != nil {
		t.Fatalf("the skipped snapshot's one record: %v", err)
	}
	if container != skipped || state != "failed" || !strings.Contains(failure, "not available on the host") {
		t.Fatalf("skipped snapshot of %s is %s %q, want failed for %s with the host's reason", container, state, failure, skipped)
	}
	if n := strings.Count(logged.String(), "automatic snapshot skipped"); n != 1 || !strings.Contains(logged.String(), skipped.String()) {
		t.Fatalf("the skip was logged %d times: %s", n, logged.String())
	}

	later := readyContainer(t, pool, f, newHost(t, pool), time.Second)
	take()
	if got := dbtest.One[uuid.UUID](t, pool, "select container_id from memory_snapshots where automatic and state = 'pending'"); got != later {
		t.Fatalf("pending snapshot of %s, want the container on a host that may checkpoint %s", got, later)
	}
}

func TestASnapshotIsRefusedAtOnceOnAHostThatDoesNotCheckpoint(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedPod(t, pool, "sandbox", 600)
	inst, err := e.CreateInstance(t.Context(), f.workspace, InstanceRequest{Release: &f.release})
	if err != nil {
		t.Fatal(err)
	}
	host := readyOnHost(t, pool, e, inst.ID)
	saysItCheckpoints(t, pool, host, false)
	var unsupported *UnsupportedError
	if _, err := e.CreateSnapshot(t.Context(), CallerUser, f.workspace, inst.ID, nil); !errors.As(err, &unsupported) {
		t.Fatalf("snapshot on a host that said it cannot checkpoint: %v, want it refused as unsupported", err)
	}
	if n := dbtest.One[int](t, pool, "select count(*) from memory_snapshots"); n != 0 {
		t.Fatalf("the refused snapshot left %d rows for the host to try", n)
	}
	dbtest.Exec(t, pool, "update hosts set checkpoints = null where id = $1", host)
	if _, err := e.CreateSnapshot(t.Context(), CallerUser, f.workspace, inst.ID, nil); err != nil {
		t.Fatalf("snapshot on a host that has not said whether it checkpoints: %v", err)
	}
}
