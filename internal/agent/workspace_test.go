package agent

import (
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

const program = "#!"

func writeTree(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		mode := os.FileMode(0o600)
		if strings.HasPrefix(body, program) {
			mode = 0o700
		}
		path := filepath.Join(dir, name)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o750), os.WriteFile(path, []byte(body), mode)); err != nil {
			t.Fatal(err)
		}
	}
}

func readTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	tree := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name, _ := filepath.Rel(dir, path)
		if d.IsDir() {
			if entries, err := os.ReadDir(path); err != nil || len(entries) == 0 {
				tree[name+"/"] = "an empty folder"
				return err
			}
			return nil
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		tree[name] = string(body)
		if info, err := d.Info(); err != nil || (info.Mode()&0o111 != 0) != strings.HasPrefix(string(body), program) {
			tree[name] += " with the wrong mode"
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

func TestAWorkspaceHoldsItsSourceWithOnlyTheNewestChangesOverIt(t *testing.T) {
	t.Parallel()
	a, _ := newTestAgent(t, newHostServer(), os.Stderr)
	archive := func(files map[string]string, removed ...string) *hostproto.Source {
		dir := t.TempDir()
		writeTree(t, dir, files)
		return serveSource(t, dir, removed...)
	}
	source := archive(map[string]string{"app.py": "app", "lib/a.py": "a", "notes": "notes", "tool": program + "tool"})
	id := uuid.NewString()
	restarted := func() *container {
		c := a.newContainer(id, "app:handle", 1, nil, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
		c.adoptChanges()
		l, err := c.listenLink(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { l.close(0) })
		c.link = l
		a.mu.Lock()
		a.containers[id] = c
		a.mu.Unlock()
		return c
	}
	update := func(changes *hostproto.Source) {
		a.handle(&hostproto.ServerMessage{Body: &hostproto.ServerMessage_Workspace{Workspace: &hostproto.UpdateWorkspace{
			ContainerId: id, Source: source, Changes: changes, Runtime: string(apitypes.Python),
		}}})
	}
	var before *hostproto.Source
	for _, step := range []struct {
		name    string
		left    map[string]string
		changes *hostproto.Source
		want    map[string]string
	}{
		{name: "a start with changes",
			changes: archive(map[string]string{"app.py": "edited", "tool": program + "new"}, "notes"),
			want:    map[string]string{"app.py": "edited", "lib/a.py": "a", "tool": program + "new"}},
		{name: "an edit taken back and a folder in a file's place",
			left:    map[string]string{"__pycache__/app.cpython-312.pyc": "edited", "output": "kept"},
			changes: archive(map[string]string{"notes/monday": "m"}, "notes"),
			want:    map[string]string{"app.py": "app", "lib/a.py": "a", "notes/monday": "m", "tool": program + "tool", "output": "kept"}},
		{name: "the same folder with another file",
			changes: archive(map[string]string{"notes/monday": "m", "notes/friday": "f"}, "notes"),
			want: map[string]string{"app.py": "app", "lib/a.py": "a", "notes/monday": "m", "notes/friday": "f",
				"tool": program + "tool", "output": "kept"}},
		{name: "a file in a folder's place",
			left:    map[string]string{"lib/__pycache__/a.cpython-312.pyc": "a", "lib/output": "lost"},
			changes: archive(map[string]string{"lib": "file"}, "lib/a.py"),
			want:    map[string]string{"app.py": "app", "lib": "file", "notes": "notes", "tool": program + "tool", "output": "kept"}},
		{name: "every edit taken back", changes: archive(nil),
			want: map[string]string{"app.py": "app", "lib/a.py": "a", "notes": "notes", "tool": program + "tool", "output": "kept"}},
	} {
		c := restarted()
		if before == nil {
			if err := c.prepareWorkspace(t.Context(), &hostproto.StartContainer{Source: source, Changes: step.changes}); err != nil {
				t.Fatal(err)
			}
		} else {
			writeTree(t, c.workspaceDir(), step.left)
			update(before)
			update(step.changes)
			testkit.Eventually(t, "the container holds "+step.name, func() bool {
				return c.snapshot().GetChanges() == step.changes.GetSha256()
			})
		}
		if got := readTree(t, c.workspaceDir()); !maps.Equal(got, step.want) {
			t.Fatalf("after %s the workspace holds %v, want %v", step.name, got, step.want)
		}
		before = step.changes
	}
}
