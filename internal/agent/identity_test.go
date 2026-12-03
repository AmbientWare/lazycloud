package agent

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func TestAHostThatCannotJoinKeepsNoIdentity(t *testing.T) {
	t.Parallel()
	capacity := &hostproto.Capacity{CpuMillis: 4000, MemoryBytes: 8 << 30}
	passed := check("capacity.max_cpu", true, "using 4000m CPU", "")
	failed := check("capacity.max_cpu", false, "requested CPU exceeds detected CPU", "lower --max-cpu")
	for _, c := range []struct {
		name         string
		unknownToken bool
		check        *hostproto.PreflightCheck
		want         error
		tokenSpent   bool
	}{
		{name: "failed preflight", check: failed, want: ErrPreflightFailed, tokenSpent: true},
		{name: "refused token", unknownToken: true, check: passed, want: ErrEnrollmentRefused},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			server := newHostServer()
			serving, address := server.serve(t, "127.0.0.1:0")
			t.Cleanup(serving.Stop)
			token := server.joinToken
			if c.unknownToken {
				token += "_unknown"
			}
			stateDir := t.TempDir()
			tokenFile := filepath.Join(stateDir, "join-token")
			if err := os.WriteFile(tokenFile, []byte(token+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), testkit.WaitLimit)
			defer cancel()
			cfg := Config{
				Server: address, ServerPlaintext: true, StateDir: stateDir, JoinTokenFile: tokenFile,
				Logger: slog.New(slog.DiscardHandler),
			}
			offered := offer{capacity: capacity, checks: []*hostproto.PreflightCheck{c.check}}
			if id, err := loadOrEnroll(ctx, cfg, offered, nil); !errors.Is(err, c.want) || id != (identity{}) {
				t.Fatalf("joining gave identity %v and %v, want %v", id, err, c.want)
			}

			server.view.mu.Lock()
			enrollments := slices.Clone(server.view.enrollments)
			server.view.mu.Unlock()
			if len(enrollments) != 1 {
				t.Fatalf("the host enrolled %d times, want once", len(enrollments))
			}
			enroll := enrollments[0]
			if enroll.GetJoinToken() != token || enroll.GetArchitecture() != runtime.GOARCH || !proto.Equal(enroll.GetCapacity(), capacity) {
				t.Fatalf("enrolled with token %q, architecture %q and capacity %v", enroll.GetJoinToken(), enroll.GetArchitecture(), enroll.GetCapacity())
			}
			if checks := enroll.GetPreflight(); len(checks) != 1 || !proto.Equal(checks[0], c.check) {
				t.Fatalf("enrollment reported checks %v, want %v", checks, c.check)
			}
			if _, err := os.Stat(identityPath(stateDir)); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("an identity remains after a failed join: %v", err)
			}
			if _, err := os.Stat(tokenFile); c.tokenSpent && !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("the join token the enrollment spent remains: %v", err)
			}
		})
	}
}
