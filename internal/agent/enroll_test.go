//go:build hostruntime

package agent

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func TestCloudHostEnrollsAndReportsSpotInterruptions(t *testing.T) {
	t.Parallel()
	metadata := newIMDSEmulator(t)
	e := newEnv(t)
	clock := newFakeClock()
	e.startAgent(func(cfg *Config) {
		cfg.JoinToken, cfg.CloudHostID, cfg.IMDSEndpoint, cfg.InterruptionPoll = "", e.server.hostID, metadata.URL, 50*time.Millisecond
		cfg.clock = clock
	})
	enroll := e.enrollment()
	if enroll.GetJoinToken() != "" || enroll.GetCloudIdentity().GetHostId() != e.server.hostID || enroll.GetCloudIdentity().GetUrl() == "" {
		t.Fatalf("cloud enrollment %v", enroll)
	}
	s := e.session()

	metadata.expireTokens()
	reclaimAt := time.Now().Add(time.Hour).Truncate(time.Second)
	metadata.setNotice("terminate", reclaimAt)
	notice := s.interruption(t, func(*hostproto.Interruption) bool { return true })
	if notice.GetReason() != "aws-ec2-spot-terminate" || !notice.GetReclaimAt().AsTime().Equal(reclaimAt) {
		t.Fatalf("interruption %v", notice)
	}

	s.end()
	s = e.session()
	s.await(t, "a message after the reconnect", func() bool { return len(s.received) > 0 })
	if again := s.messages()[0]; again.GetInterruption().GetReason() != notice.GetReason() {
		t.Fatalf("first message after reconnect %v", again)
	}

	metadata.setNotice("hibernate", time.Now().Add(-time.Minute))
	s.interruption(t, func(i *hostproto.Interruption) bool { return i.GetReason() == "aws-ec2-spot-hibernate" })
	metadata.clearNotice()
	testkit.Eventually(t, "the host reads that the notice is gone", metadata.noticeReadGone)
	clock.sleep(t, time.Minute)
	s = e.session()
	prepare := prepareCommand()
	s.send(t, prepare)
	s.reserveReady(t, prepare.GetPrepareReserve().GetAttemptId())
	for _, m := range s.messages() {
		if m.GetReserveReady() != nil {
			break
		}
		if m.GetInterruption() != nil {
			t.Fatalf("a host back from sleep repeated its spent notice: %v", m.GetInterruption())
		}
	}
}

func TestAgentStopsWhenItsCredentialIsRevoked(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a := e.startAgent()
	s := e.session()
	slice := e.plantSlice()
	keys := filepath.Join(e.stateDir, "storage", "buckets", "planted")
	if err := os.MkdirAll(keys, 0o700); err != nil {
		t.Fatal(err)
	}

	e.server.revoke()
	s.end()
	if err := a.exited(t); !errors.Is(err, ErrCredentialRevoked) {
		t.Fatalf("Run returned %v", err)
	}
	for _, left := range []string{identityPath(e.stateDir), slice, keys} {
		if _, err := os.Stat(left); !os.IsNotExist(err) {
			t.Fatalf("the revoked host left %s: %v", left, err)
		}
	}
}
