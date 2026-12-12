package agent

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
)

func TestAFilesystemArchiveMayHoldWhatAHostKeptWorkspaceStores(t *testing.T) {
	t.Parallel()
	c := &container{dir: t.TempDir()}
	if err := os.Mkdir(c.workspaceDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	written := bytes.Repeat([]byte("w"), 3<<20)
	if err := os.WriteFile(filepath.Join(c.workspaceDir(), "data"), written, 0o600); err != nil {
		t.Fatal(err)
	}
	const sparse = 1 << 30
	hole, err := os.Create(filepath.Join(c.workspaceDir(), "hole"))
	if err != nil {
		t.Fatal(err)
	}
	if err := hole.Truncate(sparse); err != nil {
		t.Fatal(err)
	}
	_ = hole.Close()

	const limit = 1 << 20
	root := &containertypes.HostConfig{StorageOpt: map[string]string{"size": strconv.Itoa(limit)}}
	if got, err := c.archiveBound(root); err != nil || got != limit {
		t.Fatalf("a container that keeps its own workspace may archive %d bytes, want its disk limit of %d", got, limit)
	}
	held := *root
	held.Mounts = []mount.Mount{{Type: mount.TypeBind, Source: c.workspaceDir(), Target: containerWorkspace}}
	got, err := c.archiveBound(&held)
	if err != nil {
		t.Fatal(err)
	}
	if got < limit+int64(len(written)) {
		t.Fatalf("a container with a full disk and %d bytes in its workspace may archive %d bytes", len(written), got)
	}
	if got >= limit+sparse {
		t.Fatalf("the bound of %d counts a sparse file by its length", got)
	}
}
