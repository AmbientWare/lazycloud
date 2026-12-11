package agent

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/moby/moby/client"

	"github.com/AmbientWare/lazycloud/internal/cpu"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

const (
	defaultMetricsInterval = 5 * time.Second
	cgroupRoot             = "/sys/fs/cgroup"
	gpuSampleTimeout       = 2 * time.Second
)

type usageSource struct {
	cgroupDir string
	pid       int
	gpus      []string
}

type usageCounters struct {
	at                 time.Time
	cpuUsec            uint64
	diskRead, diskWrit uint64
	netRx, netTx       uint64
}

func (c *container) watchUsage(ctx context.Context) {
	inspect, err := c.a.docker.ContainerInspect(ctx, c.dockerName(), client.ContainerInspectOptions{})
	if err != nil || inspect.Container.State == nil || inspect.Container.State.Pid == 0 {
		c.log.Warn("container metrics are unavailable: cannot inspect the container", "error", err)
		return
	}
	pid := inspect.Container.State.Pid
	dir, err := cgroupDir(pid)
	if err != nil {
		c.log.Warn("container metrics are unavailable", "error", err)
		return
	}
	source := &usageSource{cgroupDir: dir, pid: pid}
	if hc := inspect.Container.HostConfig; hc != nil {
		for _, req := range hc.DeviceRequests {
			source.gpus = append(source.gpus, req.DeviceIDs...)
		}
	}
	c.usage.Store(source)
}

func cgroupDir(pid int) (string, error) {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cgroup"))
	if err != nil {
		return "", fmt.Errorf("read the cgroup of pid %d: %w", pid, err)
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if path, ok := strings.CutPrefix(line, "0::"); ok {
			return filepath.Join(cgroupRoot, filepath.Clean("/"+path)), nil
		}
	}
	return "", fmt.Errorf("pid %d has no cgroup v2 hierarchy", pid)
}

func (a *Agent) sampleUsage(ctx context.Context) {
	interval := a.cfg.MetricsInterval
	if interval <= 0 {
		interval = defaultMetricsInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	previous := map[*usageSource]*usageCounters{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		began := time.Now()
		containers := a.trackedContainers()
		var gpus map[string]*hostproto.GPUSample
		var samples []*hostproto.ContainerSample
		sampled := make(map[*usageSource]*usageCounters, len(previous))
		for _, c := range containers {
			source := c.usage.Load()
			if source == nil || c.hasExited() {
				continue
			}
			if len(source.gpus) > 0 && gpus == nil {
				gpus = readGPUs(ctx)
			}
			s, counters := source.sample(c.id, previous[source], time.Now(), a.topology, gpus)
			sampled[source] = counters
			if s != nil {
				samples = append(samples, s)
			}
		}
		previous = sampled
		a.metrics.sampling.Observe(time.Since(began).Seconds())
		a.metrics.samples.Add(float64(len(samples)))
		var egress []*hostproto.EgressCounter
		if filter := a.pods.filter; filter != nil {
			var err error
			if egress, err = filter.egressTotals(); err != nil {
				a.log.Warn("reading the egress counters failed", "error", err)
			}
		}
		if len(samples)+len(egress) > 0 {
			a.reportIfRoom(&hostproto.HostMessage{Body: &hostproto.HostMessage_Metrics{Metrics: &hostproto.ContainerMetrics{Samples: samples, Egress: egress}}})
		}
	}
}

func (s *usageSource) sample(id string, prev *usageCounters, now time.Time, topology cpu.Topology,
	gpus map[string]*hostproto.GPUSample,
) (*hostproto.ContainerSample, *usageCounters) {
	usage, ok := readKeyed(filepath.Join(s.cgroupDir, "cpu.stat"))["usage_usec"]
	if !ok {
		return nil, prev
	}
	mem := readKeyed(filepath.Join(s.cgroupDir, "memory.stat"))
	swap, _ := readNumber(filepath.Join(s.cgroupDir, "memory.swap.current"))
	diskRead, diskWrite := readIOStat(filepath.Join(s.cgroupDir, "io.stat"))
	netRx, netTx := readNetDev(filepath.Join("/proc", strconv.Itoa(s.pid), "net", "dev"))
	current := &usageCounters{at: now, cpuUsec: usage, diskRead: diskRead, diskWrit: diskWrite, netRx: netRx, netTx: netTx}
	if prev == nil {
		return nil, current
	}
	elapsed := now.Sub(prev.at).Milliseconds()
	if elapsed <= 0 {
		return nil, current
	}
	out := &hostproto.ContainerSample{
		ContainerId:  id,
		IntervalMs:   intervalMs(elapsed),
		CpuUsageUsec: topology.CPUTime(delta(current.cpuUsec, prev.cpuUsec)),
		// Shared memory counts whether or not a process maps it: a sandbox
		// keeps all of its workload's memory there, and a fork unmaps it.
		MemoryRssBytes:  mem["anon"] + mem["shmem"],
		MemorySwapBytes: swap,
		NetworkRxBytes:  delta(current.netRx, prev.netRx),
		NetworkTxBytes:  delta(current.netTx, prev.netTx),
		DiskReadBytes:   delta(current.diskRead, prev.diskRead),
		DiskWriteBytes:  delta(current.diskWrit, prev.diskWrit),
	}
	for _, uuid := range s.gpus {
		if g, ok := gpus[uuid]; ok {
			out.Gpus = append(out.Gpus, g)
		}
	}
	return out, current
}

func intervalMs(elapsed int64) uint32 {
	switch {
	case elapsed <= 0:
		return 0
	case elapsed > math.MaxUint32:
		return math.MaxUint32
	}
	return uint32(elapsed)
}

func delta(current, prev uint64) uint64 {
	if current < prev {
		return current
	}
	return current - prev
}

func readNumber(path string) (uint64, bool) {
	data, err := os.ReadFile(path) //nolint:gosec // A fixed file name in the kernel's cgroup for a Docker-reported pid.
	if err != nil {
		return 0, false
	}
	v, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
	return v, err == nil
}

func readKeyed(path string) map[string]uint64 {
	out := map[string]uint64{}
	data, err := os.ReadFile(path) //nolint:gosec // A fixed file name in the kernel's cgroup for a Docker-reported pid.
	if err != nil {
		return out
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		key, value, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		if v, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64); err == nil {
			out[key] = v
		}
	}
	return out
}

func readIOStat(path string) (read, write uint64) {
	data, err := os.ReadFile(path) //nolint:gosec // A fixed file name in the kernel's cgroup for a Docker-reported pid.
	if err != nil {
		return 0, 0
	}
	for field := range strings.FieldsSeq(string(data)) {
		key, value, ok := strings.Cut(field, "=")
		if !ok {
			continue
		}
		v, err := strconv.ParseUint(value, 10, 64)
		if err != nil {
			continue
		}
		switch key {
		case "rbytes":
			read += v
		case "wbytes":
			write += v
		}
	}
	return read, write
}

func readNetDev(path string) (rx, tx uint64) {
	data, err := os.ReadFile(path) //nolint:gosec // /proc/<pid>/net/dev with an integer pid.
	if err != nil {
		return 0, 0
	}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		name, counters, ok := strings.Cut(scanner.Text(), ":")
		if !ok || strings.TrimSpace(name) == "lo" {
			continue
		}
		fields := strings.Fields(counters)
		if len(fields) < 9 {
			continue
		}
		r, errR := strconv.ParseUint(fields[0], 10, 64)
		t, errT := strconv.ParseUint(fields[8], 10, 64)
		if errR == nil && errT == nil {
			rx += r
			tx += t
		}
	}
	return rx, tx
}

func readGPUs(ctx context.Context) map[string]*hostproto.GPUSample {
	return gpuSamples(queryGPUs(ctx, gpuSampleTimeout, "uuid,name,utilization.gpu,memory.used,memory.total"))
}

func gpuSamples(rows [][]string) map[string]*hostproto.GPUSample {
	out := map[string]*hostproto.GPUSample{}
	for _, row := range rows {
		util, _ := strconv.ParseUint(row[2], 10, 32)
		used, _ := strconv.ParseUint(row[3], 10, 64)
		total, _ := strconv.ParseUint(row[4], 10, 64)
		out[row[0]] = &hostproto.GPUSample{
			Name: row[1], UtilizationPercent: uint32(util),
			MemoryUsedBytes: used << 20, MemoryTotalBytes: total << 20,
		}
	}
	return out
}
