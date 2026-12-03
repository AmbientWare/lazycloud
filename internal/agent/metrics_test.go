//go:build hostruntime

package agent

import (
	"slices"
	"testing"
	"time"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func TestAStartReportsItsStagesInOrder(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.startAgent()
	s := e.session()
	start := e.startCommand("app:handle", 1)
	s.send(t, start)
	var kinds []hostproto.StartupStageKind
	for _, stage := range s.phase(t, start.GetStart().GetContainerId(), ready).GetStartup() {
		kinds = append(kinds, stage.GetKind())
		if stage.GetFinishedAt().AsTime().Before(stage.GetStartedAt().AsTime()) {
			t.Fatalf("stage ends before it starts: %v", stage)
		}
	}
	if want := []hostproto.StartupStageKind{
		hostproto.StartupStageKind_STARTUP_STAGE_KIND_IMAGE, hostproto.StartupStageKind_STARTUP_STAGE_KIND_SOURCE,
		hostproto.StartupStageKind_STARTUP_STAGE_KIND_CREATE, hostproto.StartupStageKind_STARTUP_STAGE_KIND_RUNTIME,
	}; !slices.Equal(kinds, want) {
		t.Fatalf("stages %v", kinds)
	}
}

func TestAgentSamplesAContainerUntilItExits(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.metricsInterval = 200 * time.Millisecond
	e.startAgent()
	s := e.session()
	other := e.startReady(s, 1)
	id := e.startReady(s, 1)
	var samples []*hostproto.ContainerSample
	testkit.Eventually(t, "three samples of "+id+" show processor time", func() bool {
		e.completion(e.task(id, `{"args": ["total", [1]]}`))
		samples = nil
		var cpu uint64
		for _, m := range s.messages() {
			for _, sample := range m.GetMetrics().GetSamples() {
				if sample.GetContainerId() == id {
					samples = append(samples, sample)
					cpu += sample.GetCpuUsageUsec()
				}
			}
		}
		return len(samples) >= 3 && cpu > 0
	})
	for _, sample := range samples {
		if sample.GetMemoryRssBytes() < 1<<20 {
			t.Fatalf("sample %v", sample)
		}
	}

	s.send(t, stopCommand(id, 5))
	s.phase(t, id, exited)
	var afterExit []*hostproto.ContainerMetrics
	s.await(t, "two metrics reports, which "+other+" keeps coming, after the exit of "+id, func() bool {
		afterExit = nil
		gone := false
		for _, m := range s.received {
			if r := m.GetContainer(); r.GetContainerId() == id && r.GetPhase() == exited {
				gone = true
			}
			if gone && m.GetMetrics() != nil {
				afterExit = append(afterExit, m.GetMetrics())
			}
		}
		return len(afterExit) >= 2
	})
	takenAfterExit := afterExit[1]
	for _, sample := range takenAfterExit.GetSamples() {
		if sample.GetContainerId() == id {
			t.Fatalf("an exited container was sampled: %v", sample)
		}
	}
}
