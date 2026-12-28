package agent

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/cpu"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

const (
	reserveMemoryFloorBytes = 512 << 20
	reserveMemoryFraction   = 10
)

func reservedMemory(total int64) int64 {
	return max(reserveMemoryFloorBytes, total/reserveMemoryFraction)
}

const gpuQueryTimeout = 5 * time.Second

const (
	severityInfo    = "info"
	severityWarning = "warning"
	severityError   = "error"
)

// Limits caps what the host offers. Zero values offer what was detected.
type Limits struct {
	CPUMillis   cpu.Millis
	MemoryBytes int64
	// GPUs offers the first GPUs detected, none when zero; nil offers all.
	// GPUIDs names them instead.
	GPUs   *int
	GPUIDs []string
}

type gpuDevice struct {
	Index string
	UUID  string
	Model string
}

type detected struct {
	architecture string
	processor    cpu.Processor
	topology     cpu.Topology
	cpuMillis    cpu.Millis
	memoryBytes  int64
	gpus         []gpuDevice
}

func detect(ctx context.Context) (detected, error) {
	memory, err := memTotal()
	if err != nil {
		return detected{}, err
	}
	topology, err := detectTopology(cpuRoot)
	if err != nil {
		return detected{}, err
	}
	cpuinfo, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return detected{}, fmt.Errorf("read the processor: %w", err)
	}
	return detected{
		architecture: runtime.GOARCH, processor: cpu.ParseProcessor(string(cpuinfo)), topology: topology,
		cpuMillis: topology.CPUMillis(), memoryBytes: memory, gpus: detectGPUs(ctx),
	}, nil
}

const cpuRoot = "/sys/devices/system/cpu"

func detectTopology(root string) (cpu.Topology, error) {
	lists, err := filepath.Glob(filepath.Join(root, "cpu[0-9]*", "topology", "thread_siblings_list"))
	if err != nil {
		return cpu.Topology{}, fmt.Errorf("list the CPU topology: %w", err)
	}
	cores := map[string]bool{}
	for _, path := range lists {
		siblings, err := os.ReadFile(path) //nolint:gosec // Globbed under the constant cpuRoot.
		if err != nil {
			return cpu.Topology{}, fmt.Errorf("read the CPU topology: %w", err)
		}
		cores[strings.TrimSpace(string(siblings))] = true
	}
	t := cpu.Topology{Threads: len(lists), Cores: len(cores)}
	return t, t.Validate()
}

type offer struct {
	capacity *hostproto.Capacity
	gpus     []gpuDevice
	checks   []*hostproto.PreflightCheck
}

func (o offer) failed() []*hostproto.PreflightCheck {
	var failed []*hostproto.PreflightCheck
	for _, check := range o.checks {
		if !check.GetOk() && check.GetSeverity() == severityError {
			failed = append(failed, check)
		}
	}
	return failed
}

func resolveOffer(machine detected, limits Limits) offer {
	o := offer{capacity: &hostproto.Capacity{
		CpuMillis:   int64(machine.cpuMillis),
		MemoryBytes: max(0, machine.memoryBytes-reservedMemory(machine.memoryBytes)),
	}}
	if limits.CPUMillis > 0 {
		ok := limits.CPUMillis <= machine.cpuMillis
		message := "requested CPU exceeds detected CPU"
		if ok {
			o.capacity.CpuMillis = int64(limits.CPUMillis)
			message = fmt.Sprintf("using %dm CPU", limits.CPUMillis)
		}
		o.checks = append(o.checks, check("capacity.max_cpu", ok, message, "lower --max-cpu to at most the host's cores"))
	} else {
		o.checks = append(o.checks, check("capacity.max_cpu", true, fmt.Sprintf("using %dm CPU", o.capacity.GetCpuMillis()), ""))
	}
	if limits.MemoryBytes > 0 {
		ok := limits.MemoryBytes <= machine.memoryBytes
		message := "requested memory exceeds detected memory"
		if ok {
			o.capacity.MemoryBytes = limits.MemoryBytes
			message = fmt.Sprintf("using %d MB memory", limits.MemoryBytes>>20)
		}
		o.checks = append(o.checks, check("capacity.max_memory", ok, message, "lower --max-memory to at most the host's memory"))
	} else {
		o.checks = append(o.checks, check("capacity.max_memory", true, fmt.Sprintf("using %d MB memory", o.capacity.GetMemoryBytes()>>20), ""))
	}

	gpus, gpuCheck := selectGPUs(machine.gpus, limits)
	if gpuCheck != nil {
		o.checks = append(o.checks, gpuCheck)
	}
	if len(gpus) == 0 {
		return o
	}
	models := []string{}
	for _, gpu := range gpus {
		if !slices.Contains(models, gpu.Model) {
			models = append(models, gpu.Model)
		}
	}
	if len(models) > 1 {
		o.checks = append(o.checks, check("gpu.model", false,
			"the offered GPUs are of mixed models: "+strings.Join(models, ", "),
			"offer GPUs of one model with --gpu-ids"))
		return o
	}
	if !nvidiaRuntimeInstalled() {
		o.checks = append(o.checks, check("nvidia-runtime", false, "the NVIDIA container runtime is not installed",
			"install the NVIDIA Container Toolkit and run nvidia-ctk runtime configure --runtime=docker"))
		return o
	}
	o.checks = append(o.checks, check("nvidia-runtime", true, "the NVIDIA container runtime is installed", ""))
	o.gpus = gpus
	o.capacity.GpuType = models[0]
	o.capacity.GpuCount = arith.ClampInt32(len(gpus))
	return o
}

func selectGPUs(gpus []gpuDevice, limits Limits) ([]gpuDevice, *hostproto.PreflightCheck) {
	switch {
	case len(limits.GPUIDs) > 0:
		selected := make([]gpuDevice, 0, len(limits.GPUIDs))
		for _, id := range limits.GPUIDs {
			i := slices.IndexFunc(gpus, func(g gpuDevice) bool { return g.Index == id || g.UUID == id })
			if i < 0 {
				return nil, check("capacity.gpu_ids", false, fmt.Sprintf("GPU id '%s' was not detected", id), "list GPUs with nvidia-smi -L")
			}
			if !slices.Contains(selected, gpus[i]) {
				selected = append(selected, gpus[i])
			}
		}
		return selected, check("capacity.gpu_ids", true, fmt.Sprintf("using %d GPUs", len(selected)), "")
	case limits.GPUs != nil:
		n := *limits.GPUs
		if n > len(gpus) {
			return nil, check("capacity.max_gpus", false, fmt.Sprintf("requested %d GPUs, detected %d", n, len(gpus)), "lower --max-gpus")
		}
		return gpus[:n], check("capacity.max_gpus", true, fmt.Sprintf("using %d GPUs", n), "")
	case len(gpus) > 0:
		return gpus, check("capacity.max_gpus", true, fmt.Sprintf("using %d GPUs", len(gpus)), "")
	}
	return nil, nil
}

func runtimeCheck(runtimeDir, architecture string) *hostproto.PreflightCheck {
	entries, _ := os.ReadDir(runtimeDir)
	if len(entries) == 0 {
		return check("runtime", false,
			fmt.Sprintf("this agent release carries no workload runtime for %s hosts", architecture),
			"join once a release with one is published, or join a machine of another architecture")
	}
	return check("runtime", true, "the release carries the workload runtime", "")
}

func check(name string, ok bool, message, remediation string) *hostproto.PreflightCheck {
	c := &hostproto.PreflightCheck{Name: name, Ok: ok, Message: message, Severity: severityInfo}
	if !ok {
		c.Severity = severityError
		c.Remediation = remediation
	}
	return c
}

func detectGPUs(ctx context.Context) []gpuDevice {
	var gpus []gpuDevice
	for _, row := range queryGPUs(ctx, gpuQueryTimeout, "index,uuid,name") {
		gpus = append(gpus, gpuDevice{Index: row[0], UUID: row[1], Model: gpuModel(row[2])})
	}
	return gpus
}

func queryGPUs(ctx context.Context, timeout time.Duration, fields string) [][]string {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "nvidia-smi", "--query-gpu="+fields, "--format=csv,noheader,nounits").Output()
	if err != nil {
		return nil
	}
	return parseGPURows(string(out), strings.Count(fields, ",")+1)
}

func parseGPURows(output string, columns int) [][]string {
	var rows [][]string
	for line := range strings.Lines(output) {
		row := strings.Split(line, ",")
		if len(row) != columns {
			continue
		}
		for i := range row {
			row[i] = strings.TrimSpace(row[i])
		}
		rows = append(rows, row)
	}
	return rows
}

func nvidiaRuntimeInstalled() bool {
	for _, name := range []string{"nvidia-ctk", "nvidia-container-runtime"} {
		if _, err := exec.LookPath(name); err == nil {
			return true
		}
	}
	return false
}

var nonAlphanumeric = regexp.MustCompile(`[^A-Z0-9]+`)

func gpuModel(name string) string {
	key := nonAlphanumeric.ReplaceAllString(strings.ToUpper(strings.TrimSpace(name)), "")
	for _, vendor := range []string{"NVIDIA", "GEFORCE", "TESLA", "QUADRO"} {
		key = strings.ReplaceAll(key, vendor, "")
	}
	if strings.Contains(key, "A100") {
		switch {
		case strings.Contains(key, "80G"):
			return "A100-80"
		case strings.Contains(key, "40G"):
			return "A100-40"
		}
	}
	for _, a := range [...]struct{ alias, model string }{
		{"RTXPRO6000", "RTXPro6000"},
		{"GH200", "GH200"}, {"H200", "H200"}, {"H100", "H100"},
		{"L40S", "L40S"}, {"L40", "L40"}, {"L4", "L4"}, {"T4", "T4"}, {"A10G", "A10G"},
	} {
		if strings.Contains(key, a.alias) {
			return a.model
		}
	}
	return key
}

// ParseCPU reads a CPU count such as 2 or 1.5.
func ParseCPU(value string) (cpu.Millis, error) {
	cores, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	if err != nil || cores <= 0 || math.IsInf(cores, 0) {
		return 0, errors.New("max cpu must be a positive number of cores")
	}
	return cpu.Millis(math.Floor(cores*1000 + 0.5)), nil
}

const (
	mibPerMiB       = 1
	mibPerGiB       = 1 << 10
	mibPerTiB       = 1 << 20
	mibPerDecimalGB = 1000
	mibPerDecimalTB = 1000 * mibPerDecimalGB
)

// ParseMemory reads a size such as 16gib, 512mb or 2048 (MB) as bytes.
func ParseMemory(value string) (int64, error) {
	text := strings.ToLower(strings.TrimSpace(value))
	scale := float64(mibPerMiB)
	for _, unit := range [...]struct {
		suffix string
		mib    float64
	}{
		{"tib", mibPerTiB}, {"tb", mibPerDecimalTB}, {"gib", mibPerGiB}, {"gb", mibPerDecimalGB}, {"gi", mibPerGiB}, {"g", mibPerDecimalGB},
		{"mib", mibPerMiB}, {"mb", mibPerMiB}, {"mi", mibPerMiB}, {"m", mibPerMiB},
	} {
		if strings.HasSuffix(text, unit.suffix) {
			text, scale = strings.TrimSpace(strings.TrimSuffix(text, unit.suffix)), unit.mib
			break
		}
	}
	amount, err := strconv.ParseFloat(text, 64)
	if err != nil || amount <= 0 || math.IsInf(amount, 0) {
		return 0, errors.New("max memory must be a positive size")
	}
	return int64(math.Floor(amount*scale+0.5)) << 20, nil
}

func memTotal() (int64, error) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, fmt.Errorf("read memory size: %w", err)
	}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		fields := bytes.Fields(scanner.Bytes())
		if len(fields) >= 2 && string(fields[0]) == "MemTotal:" {
			kib, err := strconv.ParseInt(string(fields[1]), 10, 64)
			if err != nil {
				return 0, fmt.Errorf("parse MemTotal: %w", err)
			}
			return kib << 10, nil
		}
	}
	return 0, errors.New("no MemTotal in /proc/meminfo")
}
