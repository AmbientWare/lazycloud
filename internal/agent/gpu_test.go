//go:build hostruntime

package agent

import (
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/client"

	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

func (e *env) gpuStart(gpus int) *hostproto.ServerMessage {
	start := e.startCommand("app:handle", 1)
	start.GetStart().Resources.GpuCount = arith.ClampInt32(gpus)
	return start
}

func TestAContainerHoldsEveryGPUOfTheMachineUntilItExits(t *testing.T) {
	devices := detectGPUs(t.Context())
	if len(devices) == 0 || !nvidiaRuntimeInstalled() {
		t.Skip("needs an NVIDIA GPU and the NVIDIA container runtime")
	}
	e := newEnv(t)
	everyGPU := func(cfg *Config) { cfg.Limits.GPUs = new(len(devices)) }
	first := e.startAgent(everyGPU)
	s := e.session()

	start := e.gpuStart(len(devices))
	id := start.GetStart().GetContainerId()
	s.send(t, start)
	s.phase(t, id, ready)
	inspect, err := e.docker.ContainerInspect(t.Context(), "lazycloud-"+id, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	requests := inspect.Container.HostConfig.DeviceRequests
	if len(requests) != 1 || requests[0].Driver != "nvidia" || len(requests[0].DeviceIDs) != len(devices) || !slices.Contains(requests[0].DeviceIDs, devices[0].UUID) {
		t.Fatalf("device requests %+v", requests)
	}
	out, err := exec.CommandContext(t.Context(), "docker", "exec", "lazycloud-"+id, "nvidia-smi", "-L").CombinedOutput()
	if err != nil || !strings.Contains(string(out), devices[0].UUID) {
		t.Fatalf("the container does not see its GPU: %v\n%s", err, out)
	}

	first.stop()
	e.startAgent(everyGPU)
	s = e.session()
	refused := e.gpuStart(1)
	s.send(t, refused)
	if exit := s.phase(t, refused.GetStart().GetContainerId(), exited).GetExit(); exit.GetReason() != hostproto.ExitReason_EXIT_REASON_START_FAILED {
		t.Fatalf("a start while an adopted container holds every GPU exited with %v", exit)
	}
	s.send(t, stopCommand(id, 1))
	s.phase(t, id, exited)
	next := e.gpuStart(1)
	s.send(t, next)
	s.phase(t, next.GetStart().GetContainerId(), ready)
}
