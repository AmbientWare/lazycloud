package agent

import (
	"os"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

func TestAGPUGoesToOneContainerAtATime(t *testing.T) {
	t.Parallel()
	const gpu = "GPU-0"
	for _, row := range []struct {
		name   string
		before func(*testing.T, *Agent)
		want   []string
	}{
		{name: "held by a container", before: func(t *testing.T, a *Agent) {
			if _, err := a.gpus.allocate("holder", 1); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "freed by its container's exit", before: func(t *testing.T, a *Agent) {
			start := &hostproto.StartContainer{
				ContainerId: uuid.NewString(), Image: "not an image", Resources: &hostproto.Resources{GpuCount: 1},
				Pod: &hostproto.PodWorkload{Command: []string{"true"}},
			}
			c := a.newContainer(start.GetContainerId(), "", 0, nil, hostproto.ContainerPhase_CONTAINER_PHASE_PREPARING)
			c.launch(t.Context(), start)
			if !c.hasExited() {
				t.Fatal("a container whose image has no valid name did not exit")
			}
		}, want: []string{gpu}},
		{name: "held by an adopted container", before: func(_ *testing.T, a *Agent) { a.gpus.hold("adopted", []string{gpu}) }},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			a, _ := newTestAgent(t, newHostServer(), os.Stderr)
			a.gpus.offered = []gpuDevice{{UUID: gpu}}
			row.before(t, a)
			got, err := a.gpus.allocate("next", 1)
			if !slices.Equal(got, row.want) || (err == nil) != (row.want != nil) {
				t.Fatalf("the next container was given %v (%v), want %v", got, err, row.want)
			}
		})
	}
}
