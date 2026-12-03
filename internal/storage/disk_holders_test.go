package storage_test

import (
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

func (f *fixture) secondHost() compute.HostID {
	f.t.Helper()
	return compute.HostID(dbtest.NewHost(f.t, f.pool, 1000, 1000))
}

func (f *fixture) containerOn(host compute.HostID) uuid.UUID {
	f.t.Helper()
	id := dbtest.One[uuid.UUID](f.t, f.pool, `insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes)
		values ($1, $2, (select workload_id from releases where id = $2), 'ready', $3, 1, 1000, 1000) returning id`, uuid.UUID(f.ws), f.release, uuid.UUID(host))
	return id
}

func TestHolderOnALostHostReleasesTheDisk(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t, diskSpec)
	s := f.storage
	first := f.container()
	if _, err := s.AcquireDisk(ctx, f.host, first, "root"); err != nil {
		t.Fatal(err)
	}
	if disk, err := s.GetDisk(ctx, f.ws, "root"); err != nil || disk.Holder == nil ||
		*disk.Holder != (apitypes.WorkloadRef{App: "app", Kind: apitypes.WorkloadKindFunction, Name: "fn"}) {
		t.Fatalf("disk holder: %+v err=%v", disk, err)
	}
	f.stop(first, "stopped")

	workspaces, err := s.HostMountWorkspaces(ctx, f.host)
	if err != nil || !slices.Contains(workspaces, f.ws) {
		t.Fatalf("grant workspaces of a saving holder's host: %v err=%v", workspaces, err)
	}

	other := f.secondHost()
	second := f.containerOn(other)
	if _, err := s.AcquireDisk(ctx, other, second, "root"); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("acquire while the first host can still release: %v", err)
	}
	if _, err := f.pool.Exec(ctx, `update hosts set state = 'lost' where id = $1`, uuid.UUID(f.host)); err != nil {
		t.Fatal(err)
	}
	if disk, err := s.GetDisk(ctx, f.ws, "root"); err != nil || disk.Status != apitypes.Detached {
		t.Fatalf("disk after its holder's host was lost: %+v err=%v", disk, err)
	}
	if _, err := s.AcquireDisk(ctx, other, second, "root"); err != nil {
		t.Fatalf("acquire after the first host was lost: %v", err)
	}

	if _, err := f.pool.Exec(ctx, `delete from containers where id = $1`, second); err != nil {
		t.Fatalf("delete the holder container: %v", err)
	}
	if disk, err := s.GetDisk(ctx, f.ws, "root"); err != nil || disk.Status != apitypes.Detached || disk.HolderContainerId != nil {
		t.Fatalf("disk after its holder was deleted: %+v err=%v", disk, err)
	}
}
