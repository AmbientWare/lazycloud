//go:build hostruntime

package agent

import (
	"slices"
	"testing"
	"time"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

func TestAgentReportsContainerMetricsAndStartStages(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.metricsInterval = 200 * time.Millisecond
	e.startAgent()
	s := e.session()
	// Keeps metrics coming once the sampled container is gone.
	e.startReady(s, 1)
	start := e.startCommand("app:handle", 1)
	id := start.GetStart().GetContainerId()
	s.send(t, start)
	report := s.phase(t, id, ready)
	var kinds []hostproto.StartupStageKind
	for _, stage := range report.GetStartup() {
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

	e.completion(e.task(id, `{"args": ["spam", 20000]}`))
	var cpu uint64
	var samples int
	s.until(t, func(m *hostproto.HostMessage) bool {
		for _, sample := range m.GetMetrics().GetSamples() {
			if sample.GetContainerId() != id {
				continue
			}
			if sample.GetMemoryRssBytes() < 1<<20 {
				t.Fatalf("sample %v", sample)
			}
			cpu += sample.GetCpuUsageUsec()
			samples++
		}
		return samples >= 3 && cpu > 0
	})

	s.send(t, stopCommand(id, 5))
	s.phase(t, id, exited)
	// A sample taken as the container exited may follow its exit; the one
	// after that was taken later.
	later := 0
	s.until(t, func(m *hostproto.HostMessage) bool {
		if m.GetMetrics() == nil {
			return false
		}
		if later++; later < 2 {
			return false
		}
		for _, sample := range m.GetMetrics().GetSamples() {
			if sample.GetContainerId() == id {
				t.Fatalf("an exited container was sampled: %v", sample)
			}
		}
		return true
	})
}
