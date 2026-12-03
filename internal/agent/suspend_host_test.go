//go:build hostruntime

package agent

import (
	"context"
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

func (c *fakeClock) gap() time.Duration { return time.Duration(c.gapNanos.Load()) }

func (c *fakeClock) jumped(ctx context.Context) error {
	select {
	case <-c.jumps:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (*fakeClock) close() error { return nil }

func (c *fakeClock) sleep(t *testing.T, d time.Duration) {
	t.Helper()
	c.gapNanos.Add(int64(d))
	select {
	case c.jumps <- struct{}{}:
	case <-time.After(10 * time.Second):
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
	return s.until(t, 30*time.Second, func(m *hostproto.HostMessage) bool {
		return m.GetReserveReady().GetAttemptId() == attempt
	}).GetReserveReady()
}

func TestAgentReconnectsAndReportsTheSleepAfterAResume(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	clock := newFakeClock()
	e.startAgent(func(c *Config) { c.clock = clock })
	s := e.session()

	prepare := prepareCommand()
	s.send(t, prepare)
	ready := s.reserveReady(t, prepare.GetPrepareReserve().GetAttemptId())
	if ready.GetRefused() != "" || ready.GetRequestId() != prepare.GetPrepareReserve().GetRequestId() ||
		ready.GetBootId() != s.hello.GetBootId() || ready.GetAgentVersion() != "test" {
		t.Fatalf("reserve ready %v", ready)
	}

	backoff := minSessionBackoff
	for range 4 {
		close(s.end)
		s = e.session()
		backoff *= 2
	}
	backoff /= 2
	resumed := time.Now()
	clock.sleep(t, 42*time.Second)
	waited := time.NewTimer(backoff)
	defer waited.Stop()
	select {
	case s = <-e.server.sessions:
	case <-waited.C:
		t.Fatalf("no session %s after a resume, the backoff the reconnect would wait", backoff)
	}
	t.Logf("resume to new session: %s", time.Since(resumed))
	if got := s.hello.GetSleepAttemptId(); got != prepare.GetPrepareReserve().GetAttemptId() {
		t.Fatalf("hello names attempt %q", got)
	}
	if got := s.hello.GetSleptSeconds(); got < 41.9 || got > 42.1 {
		t.Fatalf("hello reports %v slept seconds", got)
	}
}

func TestAgentRemembersTheSleepAttemptAcrossRestarts(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	first := e.startAgent(func(c *Config) { c.clock = newFakeClock() })
	s := e.session()
	prepare := prepareCommand()
	s.send(t, prepare)
	if ready := s.reserveReady(t, prepare.GetPrepareReserve().GetAttemptId()); ready.GetRefused() != "" {
		t.Fatalf("refused: %s", ready.GetRefused())
	}
	first.stop()
	e.startAgent(func(c *Config) { c.clock = newFakeClock() })
	if got := e.session().hello.GetSleepAttemptId(); got != prepare.GetPrepareReserve().GetAttemptId() {
		t.Fatalf("hello after restart names attempt %q", got)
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
	if ready := s.reserveReady(t, prepare.GetPrepareReserve().GetAttemptId()); !strings.Contains(ready.GetRefused(), "containers still run here") {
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
