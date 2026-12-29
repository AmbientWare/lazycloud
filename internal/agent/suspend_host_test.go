//go:build hostruntime

package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

type fakeClock struct {
	gapNanos atomic.Int64
	jumps    chan struct{}
}

func newFakeClock() *fakeClock { return &fakeClock{jumps: make(chan struct{})} }

func (c *fakeClock) Gap() time.Duration { return time.Duration(c.gapNanos.Load()) }

func (c *fakeClock) Jumped(ctx context.Context) error {
	select {
	case <-c.jumps:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (*fakeClock) Close() error { return nil }

func (c *fakeClock) sleep(t *testing.T, d time.Duration) {
	t.Helper()
	c.gapNanos.Add(int64(d))
	select {
	case c.jumps <- struct{}{}:
	case <-time.After(testkit.WaitLimit):
		t.Fatal("the agent is not watching for clock jumps")
	}
}

func prepareCommand() *hostproto.ServerMessage {
	return &hostproto.ServerMessage{CommandId: uuid.NewString(), Body: &hostproto.ServerMessage_PrepareReserve{PrepareReserve: &hostproto.PrepareReserve{
		RequestId: uuid.NewString(), AttemptId: uuid.NewString(),
	}}}
}

func (s *serverSession) reserveReady(t *testing.T, attempt string) *hostproto.ReserveReady {
	t.Helper()
	return awaited(t, s.await, "the answer to the reserve stop of attempt "+attempt, func() *hostproto.ReserveReady { return s.reserve[attempt] })
}

func (s *serverSession) interruption(t *testing.T, match func(*hostproto.Interruption) bool) *hostproto.Interruption {
	t.Helper()
	var notice *hostproto.Interruption
	s.await(t, "an interruption notice", func() bool {
		for _, m := range s.received {
			if m.GetInterruption() != nil && match(m.GetInterruption()) {
				notice = m.GetInterruption()
				return true
			}
		}
		return false
	})
	return notice
}

func (e *env) lastSessionRetry() string {
	e.logs.mu.Lock()
	defer e.logs.mu.Unlock()
	last := ""
	for line := range strings.Lines(e.logs.buf.String()) {
		if _, retry, ok := strings.Cut(line, "retry_in="); ok && strings.Contains(line, `msg="session ended"`) {
			last = strings.TrimSpace(retry)
		}
	}
	return last
}

func TestAgentReconnectsAndReportsTheSleepAfterAResume(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	clock := newFakeClock()
	watched := func(c *Config) { c.clock = clock }
	a := e.startAgent(watched)
	s := e.session()

	prepare := prepareCommand()
	attempt := prepare.GetPrepareReserve().GetAttemptId()
	s.send(t, prepare)
	ready := s.reserveReady(t, attempt)
	if ready.GetRefused() != "" || ready.GetRequestId() != prepare.GetPrepareReserve().GetRequestId() ||
		ready.GetBootId() != s.hello.GetBootId() || ready.GetAgentVersion() != "test" {
		t.Fatalf("reserve ready %v", ready)
	}

	s.end()
	e.session()
	fresh := e.lastSessionRetry()
	clock.sleep(t, 42*time.Second)
	s = e.session()
	if got := s.hello.GetSleepAttemptId(); got != attempt {
		t.Fatalf("hello names attempt %q", got)
	}
	if got := s.hello.GetSleptSeconds(); got != 42 {
		t.Fatalf("hello reports %v slept seconds", got)
	}
	// Only a reconnect that skipped its wait starts the backoff over.
	s.end()
	e.session()
	if got := e.lastSessionRetry(); fresh == "" || got != fresh {
		t.Fatalf("the session after a resume ended with a retry in %s, want %s as the first did: the resume waited out its backoff", got, fresh)
	}

	a.stop()
	a = e.startAgent(watched)
	if hello := e.session().hello; hello.GetSleepAttemptId() != attempt || hello.GetSleptSeconds() != 42 {
		t.Fatalf("hello after a restart names attempt %q and %v slept seconds", hello.GetSleepAttemptId(), hello.GetSleptSeconds())
	}

	a.stop()
	recorded, err := loadSleepAttempt(e.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	recorded.BootID = "another boot"
	data, err := json.Marshal(recorded)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.stateDir, sleepAttemptFile), data, 0o600); err != nil {
		t.Fatal(err)
	}
	e.startAgent(watched)
	if got := e.session().hello.GetSleptSeconds(); got != 0 {
		t.Fatalf("a host that booted cold reports %v slept seconds", got)
	}
}

func TestAgentRefusesTheReserveWhileWorkRemains(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.startAgent(func(c *Config) { c.clock = newFakeClock() })
	s := e.session()
	id := e.startReady(s, 1)

	prepare := prepareCommand()
	s.send(t, prepare)
	if ready := s.reserveReady(t, prepare.GetPrepareReserve().GetAttemptId()); ready.GetRefused() == "" {
		t.Fatalf("a host running a container answered %v", ready)
	}

	s.send(t, stopCommand(id, 5))
	s.phase(t, id, exited)
	testkit.Eventually(e.t, "the stopped container's removal lets the host stop", func() bool {
		prepare := prepareCommand()
		s.send(t, prepare)
		return s.reserveReady(t, prepare.GetPrepareReserve().GetAttemptId()).GetRefused() == ""
	})
}
