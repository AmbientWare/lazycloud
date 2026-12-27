package lazycloud

import (
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"uuid"
)

func writeFiles(t *testing.T, directory string, names ...string) {
	t.Helper()
	for _, name := range names {
		path := filepath.Join(directory, filepath.FromSlash(name))
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte(name), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSourceIsWhatTheIgnoreFileLeaves(t *testing.T) {
	var containers sync.Map
	of := func(r *http.Request) *containerFiles {
		found, _ := containers.Load(r.PathValue("id"))
		return found.(*containerFiles)
	}
	newPlatform(t, map[string]route{
		"PUT /containers/{id}/files/content": func(w http.ResponseWriter, r *http.Request) { of(r).put(w, r) },
		"GET /containers/{id}/output":        func(w http.ResponseWriter, r *http.Request) { of(r).output(w, r) },
		"GET /containers/{id}":               replyJSON(map[string]any{"id": taskNumber(1), "state": "stopped"}),
	})
	for name, test := range map[string]struct {
		ignores     string
		files, want []string
	}{
		"no ignore file": {
			files: []string{"app.go", ".env", ".git/HEAD", ".idea/a.xml", "web/node_modules/a.js", "AGENTS.md"}, want: []string{"app.go"},
		},
		"the baseline always applies": {
			ignores: "data/\n", files: []string{"app.go", ".env", ".git/HEAD", ".lazycloud/program", ".idea/a.xml", "data/rows.csv"}, want: []string{".idea/a.xml", "app.go"},
		},
		"a slash at the end names only directories": {ignores: "build/", files: []string{"build", "x/build/out"}, want: []string{"build"}},
		"a slash inside names a path from the top":  {ignores: "a/b\n/top", files: []string{"a/b/c", "x/a/b", "top", "x/top"}, want: []string{"x/a/b", "x/top"}},
		"a star stays in its directory":             {ignores: "a/*.json\n**/gen/*.go", files: []string{"a/x.json", "a/b/x.json", "p/q/gen/x.go", "gen/y.go"}, want: []string{"a/b/x.json"}},
		"the last pattern that matches decides":     {ignores: "*.log\n!keep.log\n# a comment\n", files: []string{"debug.log", "keep.log"}, want: []string{"keep.log"}},
		"the platform's directory never comes back": {ignores: "!.lazycloud/\n", files: []string{"app.go", ".lazycloud/app"}, want: []string{"app.go"}},
		"classes and escapes":                       {ignores: "[!a].txt\n\\!x\nq\\*", files: []string{"a.txt", "b.txt", "!x", "q*", "qq"}, want: []string{"a.txt", "qq"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			directory := t.TempDir()
			writeFiles(t, directory, test.files...)
			if test.ignores != "" {
				if err := os.WriteFile(filepath.Join(directory, sourceIgnoreFile), []byte(test.ignores), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			link := filepath.Join(t.TempDir(), "link")
			if err := os.Symlink(directory, link); err != nil {
				t.Fatal(err)
			}
			id := uuid.New().String()
			container := newContainerFiles()
			containers.Store(id, container)
			// A later round's file arrives only once the first round is whole.
			has := func(names ...string) {
				container.wait(t.Context(), func(files map[string]string) bool {
					return !slices.ContainsFunc(names, func(name string) bool { return files[name] == "" })
				})
			}
			container.output = func(http.ResponseWriter, *http.Request) {
				has(test.want...)
				writeFiles(t, directory, "zz.last")
				has("zz.last")
			}
			if _, err := (Container{ID: id}).AttachSync(t.Context(), link); err != nil {
				t.Fatal(err)
			}
			if files := slices.Sorted(maps.Keys(container.files)); !slices.Equal(files, append(test.want, "zz.last")) {
				t.Fatalf("got %q, want %q", files, test.want)
			}
		})
	}
}

type containerFiles struct {
	mu      sync.Mutex
	files   map[string]string
	changed chan struct{}
	output  route
}

func newContainerFiles() *containerFiles {
	return &containerFiles{files: map[string]string{}, changed: make(chan struct{})}
}

func (c *containerFiles) put(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	c.change(func(files map[string]string) { files[r.URL.Query().Get("path")] = string(body) })
	done(w, r)
}

func (c *containerFiles) change(change func(map[string]string)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	change(c.files)
	close(c.changed)
	c.changed = make(chan struct{})
}

func (c *containerFiles) wait(ctx context.Context, done func(map[string]string) bool) {
	for {
		c.mu.Lock()
		reached, changed := done(c.files), c.changed
		c.mu.Unlock()
		if reached {
			return
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return
		}
	}
}

func TestAttachSyncKeepsADirectoryInTheContainer(t *testing.T) {
	directory := t.TempDir()
	writeFiles(t, directory, "app.go", "sub/old", ".env")
	container := newContainerFiles()
	has := func(names ...string) func(map[string]string) bool {
		return func(files map[string]string) bool {
			return len(files) == len(names) && !slices.ContainsFunc(names, func(name string) bool { return files[name] == "" })
		}
	}
	platform := newPlatform(t, map[string]route{
		"PUT /containers/{id}/files/content": inTurn(refuse(http.StatusServiceUnavailable, "unavailable", "it starts"), container.put),
		"DELETE /containers/{id}/files": func(w http.ResponseWriter, r *http.Request) {
			container.change(func(files map[string]string) { delete(files, r.URL.Query().Get("path")) })
			done(w, r)
		},
		"GET /containers/{id}/output": func(w http.ResponseWriter, r *http.Request) {
			container.wait(r.Context(), has("app.go", "sub/old"))
			if err := os.Remove(filepath.Join(directory, "sub", "old")); err != nil {
				t.Error(err)
			}
			writeFiles(t, directory, "sub/new")
			container.wait(r.Context(), has("app.go", "sub/new"))
			events(nil, map[string]any{"id": 1, "data": "seen"})(w, r)
		},
		"GET /containers/{id}": replyJSON(map[string]any{"id": taskNumber(1), "state": "stopped", "exit_code": 0}),
	})
	var output strings.Builder
	if _, err := (Container{ID: taskNumber(1).String()}).AttachSync(WithRemoteOutput(t.Context(), &output), directory); err != nil || output.String() != "seen\n" {
		t.Fatalf("got %v, %q", err, output.String())
	}
	if _, err := os.Stat(filepath.Join(directory, sourceIgnoreFile)); err != nil {
		t.Fatalf("the ignore file to edit: %v", err)
	}
	if container.files["app.go"] != "app.go" {
		t.Fatalf("app.go was written as %q", container.files["app.go"])
	}
	for _, sent := range platform.calls("PUT /containers/" + taskNumber(1).String() + "/files/content") {
		if !strings.Contains(sent.path, "?mode=384&") {
			t.Fatalf("sent %s", sent.path)
		}
	}
}

func TestAFirstCopyThatFailsEndsItsAttach(t *testing.T) {
	outside := t.TempDir()
	writeFiles(t, outside, "secret")
	for name, test := range map[string]struct {
		prepare func(directory string) error
		refused route
	}{
		"the platform refuses a file": {
			prepare: func(directory string) error { return os.WriteFile(filepath.Join(directory, "a"), []byte("a"), 0o600) },
			refused: refuse(http.StatusRequestEntityTooLarge, "too_large", "over 64 MiB"),
		},
		"a link leaves the directory": {
			prepare: func(directory string) error {
				return os.Symlink(filepath.Join(outside, "secret"), filepath.Join(directory, "a"))
			},
			refused: done,
		},
		"there is no such directory": {prepare: os.Remove, refused: done},
	} {
		t.Run(name, func(t *testing.T) {
			directory := t.TempDir()
			if err := test.prepare(directory); err != nil {
				t.Fatal(err)
			}
			platform := newPlatform(t, map[string]route{
				"PUT /containers/{id}/files/content": test.refused,
				"GET /containers/{id}/output":        func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
				"GET /containers/{id}":               replyJSON(container()),
			})
			_, err := Container{ID: taskNumber(1).String()}.AttachSync(t.Context(), directory)
			var failed *DirectorySyncError
			if !errors.As(err, &failed) {
				t.Fatalf("got %v", err)
			}
			for _, sent := range platform.calls("PUT /containers/" + taskNumber(1).String() + "/files/content") {
				if string(sent.body) == "secret" {
					t.Fatal("a file outside the directory was sent")
				}
			}
		})
	}
}

func TestALinkInsideTheSourceIsReadThroughHoweverItIsWritten(t *testing.T) {
	directory := t.TempDir()
	writeFiles(t, directory, "data/rows")
	if err := errors.Join(
		os.Symlink("data/rows", filepath.Join(directory, "relative")),
		os.Symlink(filepath.Join(directory, "data", "rows"), filepath.Join(directory, "absolute")),
	); err != nil {
		t.Fatal(err)
	}
	container := newContainerFiles()
	both := func(files map[string]string) bool { return files["relative"] != "" && files["absolute"] != "" }
	newPlatform(t, map[string]route{
		"PUT /containers/{id}/files/content": container.put,
		"GET /containers/{id}/output":        func(_ http.ResponseWriter, r *http.Request) { container.wait(r.Context(), both) },
		"GET /containers/{id}":               replyJSON(map[string]any{"id": taskNumber(1), "state": "stopped"}),
	})
	if _, err := (Container{ID: taskNumber(1).String()}).AttachSync(t.Context(), directory); err != nil {
		t.Fatal(err)
	}
	for _, link := range []string{"relative", "absolute"} {
		if container.files[link] != "data/rows" {
			t.Errorf("the %s link was synced as %q", link, container.files[link])
		}
	}
}
