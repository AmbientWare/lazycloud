package execution

import (
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

// A checkpoint-enabled release gets one automatic snapshot, of its oldest
// ready container on a host that checkpoints, and that container's host is
// woken to take it.
func TestAutomaticSnapshotTakesTheOldestReadyContainerOnce(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedFunction(t, pool, `{"checkpoint": {}}`)
	host := newHost(t, pool)
	checkpoints(t, pool, host)
	readyContainer(t, pool, f, newHost(t, pool), time.Hour)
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
	var unsupported *UnsupportedError
	if _, err := e.CreateSnapshot(t.Context(), CallerUser, f.workspace, inst.ID, nil); !errors.As(err, &unsupported) {
		t.Fatalf("snapshot on a host that reported no checkpointing: %v, want it refused as unsupported", err)
	}
	if n := dbtest.One[int](t, pool, "select count(*) from memory_snapshots"); n != 0 {
		t.Fatalf("the refused snapshot left %d rows for the host to try", n)
	}
	checkpoints(t, pool, host)
	if _, err := e.CreateSnapshot(t.Context(), CallerUser, f.workspace, inst.ID, nil); err != nil {
		t.Fatalf("snapshot on a host that checkpoints: %v", err)
	}
}
