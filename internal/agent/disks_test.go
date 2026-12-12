//go:build hostruntime

package agent

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func TestDiskLeasesReleaseUntilAccepted(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.server.takeReleasesAfterRefusing(1)
	container, disk := uuid.NewString(), uuid.NewString()
	leases := filepath.Join(e.stateDir, "disks", "leases")
	if err := os.MkdirAll(leases, 0o700); err != nil {
		t.Fatal(err)
	}
	record, err := json.Marshal([]*heldDisk{{ID: disk, Name: "root", Workspace: uuid.NewString(), Token: []byte("token")}})
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(leases, container+".json")
	if err := os.WriteFile(file, record, 0o600); err != nil {
		t.Fatal(err)
	}

	view := e.server.view
	first := e.startAgent()
	view.await(t, "the refused release reported", func() bool { return view.refusedReleases == 1 && len(view.diskFailures) > 0 })
	first.stop()
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("a refused release dropped its lease record: %v", err)
	}
	view.mu.Lock()
	reported := slices.Clone(view.diskFailures)
	view.mu.Unlock()
	if len(reported) != 1 || reported[0].GetOperation() != hostproto.DiskOperation_DISK_OPERATION_RELEASE ||
		reported[0].GetMessage() != "the machine could not save the disk's latest writes and will try again" {
		t.Fatalf("reported failures %v, want the refused release", reported)
	}

	e.startAgent()
	var released []*hostproto.ReleaseDiskRequest
	view.await(t, "the next agent's release of the disk", func() bool {
		released = slices.Clone(view.released)
		return len(released) > 0
	})
	if len(released) != 1 {
		t.Fatalf("released %d times, want once", len(released))
	}
	got := released[0]
	if got.GetContainerId() != container || got.GetDiskId() != disk || string(got.GetLeaseToken()) != "token" {
		t.Fatalf("release %v", got)
	}
	testkit.Eventually(e.t, "the lease record goes with its release", func() bool {
		_, err := os.Stat(file)
		return errors.Is(err, os.ErrNotExist)
	})
}
