// Package supervisortest builds the supervisor for tests that run it in
// containers.
package supervisortest

import (
	"context"
	"path/filepath"

	"github.com/AmbientWare/lazycloud/internal/testkit"
)

// Build compiles a static supervisor into dir and returns its path.
func Build(ctx context.Context, dir string) (string, error) {
	bin := filepath.Join(dir, "supervisor")
	return bin, testkit.GoBuild(ctx, bin, "github.com/AmbientWare/lazycloud/cmd/supervisor")
}
