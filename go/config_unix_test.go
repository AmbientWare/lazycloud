//go:build unix

package lazycloud

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestTheProfileFileMustBeTheUsersOwn(t *testing.T) {
	const file = "profiles: {default: {workspace: main, token: t}}"
	write := func(t *testing.T, path string, mode os.FileMode) {
		t.Helper()
		if err := errors.Join(os.WriteFile(path, []byte(file), mode), os.Chmod(path, mode)); err != nil {
			t.Fatal(err)
		}
	}
	platform := newPlatform(t, map[string]route{"GET /queues/jobs": replyJSON(map[string]any{"name": "jobs", "size": 3})})
	for name, test := range map[string]struct {
		make    func(t *testing.T, path string)
		refused string
	}{
		"a symlink": {refused: "symlink", make: func(t *testing.T, path string) {
			t.Helper()
			write(t, path+".real", 0o600)
			if err := os.Symlink(path+".real", path); err != nil {
				t.Fatal(err)
			}
		}},
		"a pipe": {refused: "not a regular file", make: func(t *testing.T, path string) {
			t.Helper()
			if err := syscall.Mkfifo(path, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		"a readable file is closed to others": {make: func(t *testing.T, path string) { t.Helper(); write(t, path, 0o644) }},
	} {
		t.Run(name, func(t *testing.T) {
			configure(t, nil)
			path := filepath.Join(os.Getenv("LAZYCLOUD_HOME"), "config.yaml")
			test.make(t, path)
			t.Setenv("LAZYCLOUD_ENDPOINT", platform.URL)
			_, err := Queue[int]{Name: "jobs"}.Len(t.Context())
			if test.refused != "" {
				if err == nil || !strings.Contains(err.Error(), test.refused) {
					t.Fatalf("got %v, want a refusal of %s", err, test.refused)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
				t.Fatalf("the file is %v, %v", info.Mode(), err)
			}
		})
	}
}
