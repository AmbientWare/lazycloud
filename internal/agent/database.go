package agent

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/moby/moby/api/types/mount"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

const databaseImageVolumeBytes = 64 << 10

var errDatabaseIdentity = errors.New("a database node needs an engine uid and a platform uid, neither zero and not the same")

func databaseIdentityRefusal(node *hostproto.DatabaseNode) error {
	engine, platform := node.GetEngineUid(), node.GetPlatformUid()
	if engine == 0 || platform == 0 || engine == platform {
		return errDatabaseIdentity
	}
	return nil
}

// databaseIdentity gives a database container the only users it knows: root
// for its start script, engine for the engine and lazycloud for status and
// apply. The files replace the image's, so no image user shares a uid with
// the engine.
func (c *container) databaseIdentity(node *hostproto.DatabaseNode) ([]mount.Mount, error) {
	engine, platform := node.GetEngineUid(), node.GetPlatformUid()
	dir := filepath.Join(c.dir, "identity")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create the database identity directory: %w", err)
	}
	files := []struct{ target, content string }{
		{"/etc/passwd", fmt.Sprintf("root:x:0:0:root:/root:/bin/sh\n"+
			"engine:x:%d:%d:engine:/nonexistent:/usr/sbin/nologin\n"+
			"lazycloud:x:%d:%d:lazycloud:/nonexistent:/usr/sbin/nologin\n"+
			"nobody:x:65534:65534:nobody:/nonexistent:/usr/sbin/nologin\n", engine, engine, platform, platform)},
		{"/etc/group", fmt.Sprintf("root:x:0:\nengine:x:%d:\nlazycloud:x:%d:\nnogroup:x:65534:\n", engine, platform)},
	}
	mounts := make([]mount.Mount, len(files))
	for n, f := range files {
		source := filepath.Join(dir, filepath.Base(f.target))
		if err := os.WriteFile(source, []byte(f.content), 0o644); err != nil {
			return nil, fmt.Errorf("write the database container's %s: %w", f.target, err)
		}
		mounts[n] = mount.Mount{Type: mount.TypeBind, Source: source, Target: f.target, ReadOnly: true}
	}
	return mounts, nil
}

// databaseImageVolumes covers every volume the image declares that no mount
// does. Docker would otherwise make each an anonymous volume on the host's
// root disk, which the engine uid could fill. A database keeps its data on
// its block volume and nothing in these, so each cover is empty and
// read-only.
func (a *Agent) databaseImageVolumes(ctx context.Context, image string, mounts []mount.Mount) ([]mount.Mount, error) {
	inspect, err := a.docker.ImageInspect(ctx, image)
	if err != nil {
		return nil, fmt.Errorf("inspect image %s: %w", image, err)
	}
	if inspect.Config == nil {
		return nil, nil
	}
	var covers []mount.Mount
	for _, declared := range slices.Sorted(maps.Keys(inspect.Config.Volumes)) {
		target := filepath.Clean(declared)
		if slices.ContainsFunc(mounts, func(m mount.Mount) bool { return filepath.Clean(m.Target) == target }) {
			continue
		}
		covers = append(covers, mount.Mount{Type: mount.TypeTmpfs, Target: target, ReadOnly: true,
			TmpfsOptions: &mount.TmpfsOptions{SizeBytes: databaseImageVolumeBytes, Mode: 0o555}})
	}
	return covers, nil
}
