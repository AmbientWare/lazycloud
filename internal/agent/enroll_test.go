//go:build hostruntime

package agent

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func TestAgentThatCannotJoinStopsAndKeepsNoIdentity(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name         string
		unknownToken bool
		excessCPU    bool
		want         error
	}{
		{name: "failed preflight", excessCPU: true, want: ErrPreflightFailed},
		{name: "refused token", unknownToken: true, want: ErrEnrollmentRefused},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			token := e.server.joinToken
			if c.unknownToken {
				token += "_unknown"
			}
			tokenFile := filepath.Join(e.stateDir, "join-token")
			if err := os.WriteFile(tokenFile, []byte(token+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			a := e.startAgent(func(cfg *Config) {
				cfg.JoinToken, cfg.JoinTokenFile = "", tokenFile
				if c.excessCPU {
					cfg.Limits.CPUMillis = 1 << 40
				}
			})
			enroll := e.enrollment()
			if enroll.GetJoinToken() != token || enroll.GetArchitecture() != runtime.GOARCH || enroll.GetCapacity().GetMemoryBytes() != testHostMemoryBytes {
				t.Fatalf("enrolled with token %q, architecture %q and capacity %v", enroll.GetJoinToken(), enroll.GetArchitecture(), enroll.GetCapacity())
			}
			reported := slices.ContainsFunc(enroll.GetPreflight(), func(check *hostproto.PreflightCheck) bool {
				return check.GetName() == "capacity.max_cpu" && !check.GetOk()
			})
			if reported != c.excessCPU {
				t.Fatalf("enrollment reported a failed CPU check: %v, want %v: %v", reported, c.excessCPU, enroll.GetPreflight())
			}
			if err := a.exited(t); !errors.Is(err, c.want) {
				t.Fatalf("Run returned %v", err)
			}
			if _, err := os.Stat(identityPath(e.stateDir)); !os.IsNotExist(err) {
				t.Errorf("an identity remains after a failed join: %v", err)
			}
			if _, err := os.Stat(tokenFile); c.excessCPU && !os.IsNotExist(err) {
				t.Errorf("the join token the enrollment spent remains: %v", err)
			}
		})
	}
}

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
	isInterruption := func(m *hostproto.HostMessage) bool { return m.GetInterruption() != nil }
	notice := s.until(t, isInterruption).GetInterruption()
	if notice.GetReason() != "aws-ec2-spot-terminate" || !notice.GetReclaimAt().AsTime().Equal(reclaimAt) {
		t.Fatalf("interruption %v", notice)
	}

	close(s.end)
	s = e.session()
	if again := s.until(t, func(*hostproto.HostMessage) bool { return true }); again.GetInterruption().GetReason() != notice.GetReason() {
		t.Fatalf("first message after reconnect %v", again)
	}

	metadata.setNotice("hibernate", time.Now().Add(-time.Minute))
	s.until(t, func(m *hostproto.HostMessage) bool {
		return m.GetInterruption().GetReason() == "aws-ec2-spot-hibernate"
	})
	metadata.clearNotice()
	testkit.Eventually(t, "the host reads that the notice is gone", metadata.noticeReadGone)
	clock.sleep(t, time.Minute)
	s = e.session()
	prepare := prepareCommand()
	s.send(t, prepare)
	answer := s.until(t, func(m *hostproto.HostMessage) bool { return isInterruption(m) || m.GetReserveReady() != nil })
	if isInterruption(answer) {
		t.Fatalf("a host back from sleep repeated its spent notice: %v", answer.GetInterruption())
	}
}

func TestAgentStopsWhenItsCredentialIsRevoked(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	t.Cleanup(e.stopMounts)
	a := e.startAgent()
	s := e.session()
	slice := e.plantSlice()
	keys := filepath.Join(e.stateDir, "storage", "buckets", "planted")
	if err := os.MkdirAll(keys, 0o700); err != nil {
		t.Fatal(err)
	}

	e.server.revoke()
	close(s.end)
	if err := a.exited(t); !errors.Is(err, ErrCredentialRevoked) {
		t.Fatalf("Run returned %v", err)
	}
	for _, left := range []string{identityPath(e.stateDir), slice, keys} {
		if _, err := os.Stat(left); !os.IsNotExist(err) {
			t.Fatalf("the revoked host left %s: %v", left, err)
		}
	}
}
