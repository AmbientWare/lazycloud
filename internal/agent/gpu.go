package agent

import (
	"fmt"
	"slices"
	"strings"
	"sync"

	containertypes "github.com/moby/moby/api/types/container"
)

const labelGPUs = "lazycloud.gpus"

type gpuPool struct {
	offered []gpuDevice

	mu   sync.Mutex
	held map[string][]string
}

func (p *gpuPool) allocate(container string, n int) ([]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	taken := map[string]bool{}
	for holder, uuids := range p.held {
		if holder == container {
			continue
		}
		for _, uuid := range uuids {
			taken[uuid] = true
		}
	}
	var free []string
	for _, gpu := range p.offered {
		if !taken[gpu.UUID] {
			free = append(free, gpu.UUID)
		}
	}
	if n > len(free) {
		return nil, fmt.Errorf("the container needs %d GPUs and %d of the host's %d are free", n, len(free), len(p.offered))
	}
	p.holdLocked(container, free[:n])
	return free[:n], nil
}

func (p *gpuPool) hold(container string, uuids []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.holdLocked(container, uuids)
}

func (p *gpuPool) holdLocked(container string, uuids []string) {
	if p.held == nil {
		p.held = map[string][]string{}
	}
	p.held[container] = uuids
}

func (p *gpuPool) release(container string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.held, container)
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
