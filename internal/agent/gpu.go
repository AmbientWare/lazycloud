package agent

import (
	"fmt"
	"slices"
	"strings"

	containertypes "github.com/moby/moby/api/types/container"
)

const labelGPUs = "lazycloud.gpus"

func (a *Agent) allocateGPUs(c *container, n int) ([]string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	free := a.freeGPUsLocked(c)
	if n > len(free) {
		return nil, fmt.Errorf("the container needs %d GPUs and %d of the host's %d are free", n, len(free), len(a.gpus))
	}
	c.underAgentMu.gpus = free[:n]
	return c.underAgentMu.gpus, nil
}

func (a *Agent) holdGPUs(c *container, uuids []string) {
	a.mu.Lock()
	c.underAgentMu.gpus = uuids
	a.mu.Unlock()
}

func (a *Agent) freeGPUsLocked(c *container) []string {
	taken := map[string]bool{}
	for _, other := range a.containers {
		if other == c || other.hasExited() {
			continue
		}
		for _, uuid := range other.underAgentMu.gpus {
			taken[uuid] = true
		}
	}
	var free []string
	for _, gpu := range a.gpus {
		if !taken[gpu.UUID] {
			free = append(free, gpu.UUID)
		}
	}
	return free
}

func gpuRequest(uuids []string) []containertypes.DeviceRequest {
	if len(uuids) == 0 {
		return nil
	}
	return []containertypes.DeviceRequest{{Driver: "nvidia", DeviceIDs: slices.Clone(uuids), Capabilities: [][]string{{"gpu"}}}}
}

func parseGPULabel(value string) []string {
	if value == "" {
		return nil
	}
	return strings.Split(value, ",")
}
