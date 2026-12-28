package execution

import (
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

func disableCheckpoints(t *testing.T, pool *pgxpool.Pool, host uuid.UUID) {
	t.Helper()
	dbtest.Exec(t, pool, "update hosts set checkpoints = false where id = $1", host)
}

func TestAutomaticSnapshotTakesTheOldestReadyContainerOnce(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedFunction(t, pool, `{"checkpoint": {}}`)
	host, cannot := newHost(t, pool), newHost(t, pool)
	disableCheckpoints(t, pool, cannot)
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
	disableCheckpoints(t, pool, cannot)
	skipped := readyContainer(t, pool, f, cannot, time.Hour)
	take := func() {
		t.Helper()
		if err := e.TakeAutomaticSnapshots(t.Context(), slog.New(slog.DiscardHandler)); err != nil {
			t.Fatal(err)
		}
	}
	take()
	take()
	if of := dbtest.One[[]uuid.UUID](t, pool, "select array_agg(container_id) from memory_snapshots where automatic and state = 'failed' and failure <> ''"); !slices.Equal(of, []uuid.UUID{skipped}) {
		t.Fatalf("two passes recorded failed snapshots of %v, want one of %s with the host's reason", of, skipped)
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
	disableCheckpoints(t, pool, host)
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

func TestAnAutomaticSnapshotIsKeptAndRestoredPerProcessor(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedFunction(t, pool, `{"checkpoint": {}}`)
	onHost := func(processor string) uuid.UUID {
		t.Helper()
		host := newHost(t, pool)
		dbtest.Exec(t, pool, "update hosts set processor = nullif($2, '') where id = $1", host, processor)
		return readyContainer(t, pool, f, host, time.Minute)
	}
	take := func() {
		t.Helper()
		if err := e.TakeAutomaticSnapshots(t.Context(), slog.New(slog.DiscardHandler)); err != nil {
			t.Fatal(err)
		}
	}
	containers := map[string]uuid.UUID{}
	join := func(processor string) { containers[processor] = onHost(processor) }
	join("intel")
	join("")
	take()
	join("amd")
	onHost("amd")
	take()
	take()
	if n := dbtest.One[int](t, pool, "select count(*) from memory_snapshots where automatic"); n != len(containers) {
		t.Fatalf("%d automatic snapshots, want one for each of %d processors", n, len(containers))
	}
	taken := map[string]uuid.UUID{}
	for processor := range containers {
		var snapshot, container uuid.UUID
		if err := pool.QueryRow(t.Context(), `
select s.id, s.container_id from memory_snapshots s where coalesce(s.processor, '') = $1`, processor).Scan(&snapshot, &container); err != nil {
			t.Fatal(err)
		}
		host := dbtest.One[uuid.UUID](t, pool, "select host_id from containers where id = $1", container)
		if err := e.CompleteSnapshot(t.Context(), compute.HostID(host), SnapshotOutcome{
			Snapshot: snapshot, Container: ContainerID(container), SizeBytes: 1, SHA256: strings.Repeat("a", 64),
		}); err != nil {
			t.Fatal(err)
		}
		taken[processor] = snapshot
	}
	for processor, container := range containers {
		restore, err := e.RestoreFor(t.Context(), ContainerID(container))
		if err != nil || restore == nil || restore.Snapshot != taken[processor] {
			t.Errorf("a container on processor %q restores %+v, %v; want its own processor's snapshot %s", processor, restore, err, taken[processor])
		}
	}
	elsewhere := onHost("another")
	if restore, err := e.RestoreFor(t.Context(), ContainerID(elsewhere)); err != nil || restore != nil {
		t.Errorf("a container on a processor with no snapshot restores %+v, %v; want a cold start", restore, err)
	}
}

func TestASnapshotRecordsTheProcessorItWasTakenOn(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := NewExecution(pool)
	f := deployedPod(t, pool, "sandbox", 600)
	inst, err := e.CreateInstance(t.Context(), f.workspace, InstanceRequest{Release: &f.release})
	if err != nil {
		t.Fatal(err)
	}
	dbtest.Exec(t, pool, "update hosts set processor = 'intel' where id = $1", readyOnHost(t, pool, e, inst.ID))
	snapshot, err := e.CreateSnapshot(t.Context(), CallerUser, f.workspace, inst.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := dbtest.One[string](t, pool, "select coalesce(processor, '') from memory_snapshots where id = $1", snapshot.ID); got != "intel" {
		t.Fatalf("the snapshot records processor %q, want its host's", got)
	}
}
