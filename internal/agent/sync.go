package agent

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/AmbientWare/lazycloud/internal/hostproto"

	"github.com/AmbientWare/lazycloud/internal/arith"
)

const removedRecord = "LAZYCLOUD.removed"

func (d *dataLink) serveSync(ctx context.Context, stream forwardStream, in *inbound, c *container, source *hostproto.Source) {
	if c == nil || c.hasExited() {
		_ = stream.Send(hostproto.ForwardRefusal(hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_NOT_RUNNING, "the container does not run on this host"))
		return
	}
	written, removed, err := d.a.applySync(ctx, c.workspaceDir(), source, in)
	if err != nil {
		_ = stream.Send(hostproto.ForwardRefusal(hostproto.ForwardErrorKind_FORWARD_ERROR_KIND_FAILED, err.Error()))
		return
	}
	c.reload()
	c.log.Info("workspace synced", "written", written, "removed", removed)
	if err := stream.Send(&hostproto.ForwardUp{Body: &hostproto.ForwardUp_Synced{Synced: &hostproto.SyncResult{
		Written: arith.ClampInt32(written), Removed: arith.ClampInt32(removed),
	}}}); err != nil {
		return
	}
	_ = stream.Send(&hostproto.ForwardUp{Body: &hostproto.ForwardUp_End{End: &hostproto.End{}}})
}

// applySync applies the body, then writes the source's files. Files removed
// in the body are gone by then, so a path can turn from a file into a folder.
func (a *Agent) applySync(ctx context.Context, dir string, source *hostproto.Source, r io.Reader) (written, removed int, err error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return 0, 0, fmt.Errorf("open workspace: %w", err)
	}
	defer func() { _ = root.Close() }()
	stored := ""
	if source != nil {
		if stored, err = a.sources.fetch(ctx, source); err != nil {
			return 0, 0, err
		}
	}
	written, removed, err = applySyncBody(root, r)
	if err != nil || stored == "" {
		return written, removed, err
	}
	unpacked, err := unpackSource(stored, root, writeSynced)
	return written + unpacked, removed, err
}

func applySyncBody(root *os.Root, r io.Reader) (written, removed int, err error) {
	archive := tar.NewReader(r)
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			return written, removed, nil
		}
		if err != nil {
			return written, removed, fmt.Errorf("read sync archive: %w", err)
		}
		if written+removed >= maxWorkspaceFiles {
			return written, removed, fmt.Errorf("a sync changes at most %d files", maxWorkspaceFiles)
		}
		name := filepath.FromSlash(header.Name)
		if !filepath.IsLocal(name) {
			return written, removed, fmt.Errorf("sync entry %q leaves the workspace", header.Name)
		}
		if header.PAXRecords[removedRecord] == "1" {
			if err := root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return written, removed, fmt.Errorf("remove %s: %w", header.Name, err)
			}
			if err := dropBytecode(root, name); err != nil {
				return written, removed, fmt.Errorf("remove %s: %w", header.Name, err)
			}
			removed++
			continue
		}
		switch header.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(name, 0o755); err != nil {
				return written, removed, fmt.Errorf("create %s: %w", header.Name, err)
			}
			continue
		case tar.TypeReg:
		default:
			return written, removed, fmt.Errorf("sync entry %q is not a regular file", header.Name)
		}
		if err := writeSynced(root, name, header.FileInfo().Mode().Perm(), archive); err != nil {
			return written, removed, fmt.Errorf("write %s: %w", header.Name, err)
		}
		written++
	}
}

func writeSynced(root *os.Root, name string, perm fs.FileMode, content io.Reader) error {
	if parent := filepath.Dir(name); parent != "." {
		if err := root.MkdirAll(parent, 0o755); err != nil {
			return fmt.Errorf("create directory: %w", err)
		}
	}
	temp := filepath.Join(filepath.Dir(name), "."+filepath.Base(name)+".lazycloud-sync")
	file, err := root.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm|0o600)
	if err != nil {
		return fmt.Errorf("create: %w", err)
	}
	if _, err := io.Copy(file, content); err != nil {
		_ = file.Close()
		_ = root.Remove(temp)
		return fmt.Errorf("copy: %w", err)
	}
	if err := file.Close(); err != nil {
		_ = root.Remove(temp)
		return fmt.Errorf("close: %w", err)
	}
	if err := root.Rename(temp, name); err != nil {
		_ = root.Remove(temp)
		return fmt.Errorf("replace: %w", err)
	}
	return dropBytecode(root, name)
}

// dropBytecode removes the bytecode Python cached for the module name. Python
// trusts a cache whose source has the same size and modification second, so
// an edit synced within the second the old file was written would otherwise
// leave the old module running.
func dropBytecode(root *os.Root, name string) error {
	stem, ok := strings.CutSuffix(filepath.Base(name), ".py")
	if !ok {
		return nil
	}
	cache := filepath.Join(filepath.Dir(name), "__pycache__")
	dir, err := root.Open(cache)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open bytecode cache: %w", err)
	}
	entries, err := dir.ReadDir(-1)
	_ = dir.Close()
	if err != nil {
		return fmt.Errorf("read bytecode cache: %w", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), stem+".") && strings.HasSuffix(e.Name(), ".pyc") {
			if err := root.Remove(filepath.Join(cache, e.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("remove cached bytecode: %w", err)
			}
		}
	}
	return nil
}
