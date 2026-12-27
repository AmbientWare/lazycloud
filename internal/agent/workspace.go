package agent

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/runtimes"
)

const removedComment = "LAZYCLOUD.removed"

// workspaceChanges is how a container's workspace differs from its source:
// the digest of the changes it holds, empty while they are being written, and
// every path that may differ. It is stored beside the workspace, so an agent
// that restarts knows what it adopted.
type workspaceChanges struct {
	Digest string   `json:"digest"`
	Paths  []string `json:"paths"`
}

func (c *container) changesFile() string { return filepath.Join(c.dir, "changes.json") }

func (c *container) loadChanges() (workspaceChanges, error) {
	var held workspaceChanges
	data, err := os.ReadFile(c.changesFile())
	if errors.Is(err, fs.ErrNotExist) {
		return held, nil
	}
	if err != nil {
		return held, fmt.Errorf("read the workspace's changes: %w", err)
	}
	if err := json.Unmarshal(data, &held); err != nil {
		return held, fmt.Errorf("decode the workspace's changes: %w", err)
	}
	return held, nil
}

func (c *container) storeChanges(held workspaceChanges) error {
	data, err := json.Marshal(held)
	if err != nil {
		return fmt.Errorf("encode the workspace's changes: %w", err)
	}
	if err := hostproto.WriteFile(c.changesFile(), data, 0o600); err != nil {
		return fmt.Errorf("record the workspace's changes: %w", err)
	}
	return nil
}

func (c *container) adoptChanges() {
	held, err := c.loadChanges()
	if err != nil {
		c.log.Error("reading the changes the container holds failed", "error", err)
	}
	c.changes = held.Digest
}

// updateWorkspace makes the workspace hold the newest update's files and
// reloads the runners. One worker applies the updates: wantedWorkspace is set
// for as long as it runs, and stays set once an update failed, since the
// container is then replaced by one that starts with its files.
func (c *container) updateWorkspace(update *hostproto.UpdateWorkspace) {
	if c.hasExited() {
		c.log.Info("ignoring a workspace update for an exited container")
		return
	}
	c.mu.Lock()
	working := c.wantedWorkspace != nil
	c.wantedWorkspace = update
	c.mu.Unlock()
	if !working {
		c.goWork(func(ctx context.Context) { c.applyUpdates(ctx, update) })
	}
}

func (c *container) applyUpdates(ctx context.Context, update *hostproto.UpdateWorkspace) {
	for {
		if err := c.applyUpdate(ctx, update); err != nil {
			if ctx.Err() == nil {
				c.log.Error("updating the workspace failed", "changes", update.GetChanges().GetSha256(), "error", err)
				c.fail(ctx, reasonOf(err, "the machine could not update the container's files"))
			}
			return
		}
		c.report()
		c.mu.Lock()
		newest := c.wantedWorkspace
		if newest == update {
			c.wantedWorkspace = nil
			c.mu.Unlock()
			return
		}
		c.mu.Unlock()
		update = newest
	}
}

func (c *container) applyUpdate(ctx context.Context, update *hostproto.UpdateWorkspace) error {
	digest := update.GetChanges().GetSha256()
	c.mu.Lock()
	held := c.changes == digest
	c.mu.Unlock()
	if held {
		return nil
	}
	runtime, err := runtimes.Of(apitypes.Runtime(update.GetRuntime()))
	if err != nil {
		return fmt.Errorf("read the workspace's runtime: %w", err)
	}
	if err := c.applyChanges(ctx, update.GetSource(), update.GetChanges(), runtime.Derived); err != nil {
		return err
	}
	c.mu.Lock()
	c.changes = digest
	l := c.link
	c.mu.Unlock()
	l.enqueue(&hostproto.SupervisorCommand{Body: &hostproto.SupervisorCommand_Reload{Reload: &hostproto.Reload{Changes: digest}}})
	c.log.Info("workspace updated", "changes", digest)
	return nil
}

// applyChanges makes a workspace that holds source, and any changes applied
// to it before, hold source with changes over it. derived is the pattern of
// the files running a source file left behind, which go with the old file;
// nil for a workspace nothing ran in.
func (c *container) applyChanges(ctx context.Context, source, changes *hostproto.Source, derived func(string) string) error {
	base, err := c.a.sources.open(ctx, source)
	if err != nil {
		return err
	}
	defer base.close()
	over, err := c.a.sources.open(ctx, changes)
	if err != nil {
		return err
	}
	defer over.close()
	held, err := c.loadChanges()
	if err != nil {
		return err
	}
	paths := slices.Compact(slices.Sorted(slices.Values(slices.Concat(held.Paths, over.names))))
	if err := c.storeChanges(workspaceChanges{Paths: paths}); err != nil {
		return err
	}
	root, err := os.OpenRoot(c.workspaceDir())
	if err != nil {
		return fmt.Errorf("open workspace: %w", err)
	}
	defer func() { _ = root.Close() }()
	files := make(map[string]*zip.File, len(paths))
	for _, path := range paths {
		entry, changed := over.entries[path]
		if !changed {
			entry = base.entries[path]
		}
		if entry != nil && entry.Comment != removedComment {
			files[path] = entry
		}
	}
	if err := setFiles(root, paths, files, derived); err != nil {
		return err
	}
	return c.storeChanges(workspaceChanges{Digest: changes.GetSha256(), Paths: over.names})
}

// setFiles makes each path hold its file, or nothing when files has none.
// Removals come first, so that a folder may take a removed file's place.
func setFiles(root *os.Root, paths []string, files map[string]*zip.File, derived func(string) string) error {
	for _, path := range paths {
		if files[path] != nil {
			continue
		}
		if err := removeFile(root, path); err != nil {
			return err
		}
	}
	for _, path := range paths {
		if entry := files[path]; entry != nil {
			if err := extract(root, path, entry, replaceFile); err != nil {
				return err
			}
		}
		if derived == nil {
			continue
		}
		left, err := fs.Glob(root.FS(), derived(path))
		if err != nil {
			return fmt.Errorf("find what %s left: %w", path, err)
		}
		for _, name := range left {
			if err := removeFile(root, name); err != nil {
				return err
			}
		}
	}
	return nil
}

func removeFile(root *os.Root, name string) error {
	info, err := root.Lstat(name)
	if err == nil {
		if info.IsDir() {
			return nil
		}
		err = root.Remove(name)
	}
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("remove %s: %w", name, err)
	}
	dir := filepath.Dir(name)
	for dir != "." && root.Remove(dir) == nil {
		dir = filepath.Dir(dir)
	}
	return nil
}

func replaceFile(root *os.Root, name string, perm fs.FileMode, content io.Reader) error {
	temp := filepath.Join(filepath.Dir(name), "."+filepath.Base(name)+".lazycloud-sync")
	_ = root.Remove(temp)
	err := writeNew(root, temp, perm, content)
	if err == nil {
		if info, missing := root.Lstat(name); missing == nil && info.IsDir() {
			err = root.RemoveAll(name)
		}
	}
	if err == nil {
		err = root.Rename(temp, name)
	}
	if err != nil {
		_ = root.Remove(temp)
		return fmt.Errorf("replace: %w", err)
	}
	return nil
}
