//go:build hostruntime

package agent

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func TestDiskLeasesReleaseUntilAccepted(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.server.releases = &releases{failures: 1}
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

	first := e.startAgent()
	testkit.Eventually(e.t, "the refused release is reported", func() bool {
		return e.server.releases.failuresLeft() == 0 && len(e.server.releases.failuresReported()) > 0
	})
	first.stop()
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("a refused release dropped its lease record: %v", err)
	}
	reported := e.server.releases.failuresReported()
	if len(reported) != 1 || reported[0].GetOperation() != hostproto.DiskOperation_DISK_OPERATION_RELEASE ||
		!strings.Contains(reported[0].GetMessage(), "release refused for the test") {
		t.Fatalf("reported failures %v, want the refused release", reported)
	}

	e.startAgent()
	testkit.Eventually(e.t, "the next agent releases the disk", func() bool { return e.server.releases.count() > 0 })
	if e.server.releases.count() != 1 {
		t.Fatalf("released %d times, want once", e.server.releases.count())
	}
	e.server.releases.mu.Lock()
	got := e.server.releases.released[0]
	e.server.releases.mu.Unlock()
	if got.GetContainerId() != container || got.GetDiskId() != disk || string(got.GetLeaseToken()) != "token" {
		t.Fatalf("release %v", got)
	}
	testkit.Eventually(e.t, "the lease record goes with its release", func() bool {
		_, err := os.Stat(file)
		return errors.Is(err, os.ErrNotExist)
	})
}
