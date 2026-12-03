package secrets

import (
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"
)

func TestKeyFilePermissions(t *testing.T) {
	t.Parallel()
	key := make([]byte, masterKeyBytes)
	_, _ = rand.Read(key)
	for _, tc := range []struct {
		mode os.FileMode
		ok   bool
	}{
		{0o600, true}, {0o400, true}, {0o640, true}, {0o440, true},
		{0o660, false}, {0o604, false}, {0o644, false}, {0o650, false},
	} {
		path := filepath.Join(t.TempDir(), "secrets.key")
		if err := os.WriteFile(path, key, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, tc.mode); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadFileKey(path); (err == nil) != tc.ok {
			t.Errorf("mode %o: err %v, want ok %v", tc.mode, err, tc.ok)
		}
	}
}
