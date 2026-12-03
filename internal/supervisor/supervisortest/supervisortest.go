// Package supervisortest builds the supervisor for tests that run it in
// containers.
package supervisortest

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

// Build compiles a static supervisor into dir and returns its path.
func Build(ctx context.Context, dir string) (string, error) {
	bin := filepath.Join(dir, "supervisor")
	build := exec.CommandContext(ctx, "go", "build", "-o", bin, "github.com/AmbientWare/lazycloud/cmd/supervisor") //nolint:gosec // the caller names the output directory
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		return "", fmt.Errorf("build the supervisor: %w: %s", err, out)
	}
	return bin, nil
}
