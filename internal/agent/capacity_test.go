package agent

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestOfferAppliesLimits(t *testing.T) {
	// resolveOffer offers GPUs only where it finds the NVIDIA runtime.
	bin := t.TempDir()
	if err := os.Symlink("/bin/sh", filepath.Join(bin, "nvidia-ctk")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)

	a10g := []gpuDevice{{"0", "GPU-a", "A10G"}, {"1", "GPU-b", "A10G"}}
	machine := detected{cpuMillis: 8000, memoryBytes: 16 << 30, gpus: a10g}
	for _, c := range []struct {
		name    string
		machine detected
		limits  Limits
		// failed names the preflight check the limits fail; cpu and memory
		// are asserted where the limits set them.
		failed string
		cpu    int64
		memory int64
		gpus   int32
	}{
		{name: "detected cpu is every core", machine: machine, cpu: 8000, gpus: 2},
		{name: "every core of 16", machine: detected{cpuMillis: 16000, memoryBytes: 64 << 30}, cpu: 16000},
		{name: "cpu limit", machine: machine, limits: Limits{CPUMillis: 1500}, cpu: 1500, gpus: 2},
		{name: "cpu above the machine", machine: machine, limits: Limits{CPUMillis: 9000}, failed: "capacity.max_cpu", gpus: 2},
		{name: "memory limit", machine: machine, limits: Limits{MemoryBytes: 4 << 30}, memory: 4 << 30, gpus: 2},
		{name: "memory above the machine", machine: machine, limits: Limits{MemoryBytes: 32 << 30}, failed: "capacity.max_memory", gpus: 2},
		{name: "first gpus", machine: machine, limits: Limits{GPUs: new(1)}, gpus: 1},
		{name: "no gpus", machine: machine, limits: Limits{GPUs: new(0)}},
		{name: "too many gpus", machine: machine, limits: Limits{GPUs: new(3)}, failed: "capacity.max_gpus"},
		{name: "gpu by uuid and index", machine: machine, limits: Limits{GPUIDs: []string{"GPU-b", "1"}}, gpus: 1},
		{name: "unknown gpu id", machine: machine, limits: Limits{GPUIDs: []string{"7"}}, failed: "capacity.gpu_ids"},
		{name: "mixed models", machine: detected{cpuMillis: 8000, memoryBytes: 16 << 30, gpus: append(a10g, gpuDevice{"2", "GPU-c", "T4"})}, failed: "gpu.model"},
	} {
		t.Run(c.name, func(t *testing.T) {
			o := resolveOffer(c.machine, c.limits)
			var failed []string
			for _, check := range o.failed() {
				failed = append(failed, check.GetName())
				if check.GetRemediation() == "" {
					t.Errorf("a failed limit has no remedy: %v", check)
				}
			}
			var want []string
			if c.failed != "" {
				want = []string{c.failed}
			}
			if !slices.Equal(failed, want) {
				t.Fatalf("failed checks %v, want %v", failed, want)
			}
			if c.cpu != 0 && o.capacity.GetCpuMillis() != c.cpu {
				t.Fatalf("offered %dm CPU, want %dm", o.capacity.GetCpuMillis(), c.cpu)
			}
			if c.memory != 0 && o.capacity.GetMemoryBytes() != c.memory {
				t.Fatalf("offered %d bytes of memory, want %d", o.capacity.GetMemoryBytes(), c.memory)
			}
			if got := o.capacity.GetGpuCount(); got != c.gpus || (got > 0) != (o.capacity.GetGpuType() != "") {
				t.Fatalf("offered %d %q GPUs, want %d", got, o.capacity.GetGpuType(), c.gpus)
			}
		})
	}

	for name, want := range map[string]string{
		"Tesla T4":              "T4",
		"NVIDIA A10G":           "A10G",
		"NVIDIA L4":             "L4",
		"NVIDIA L40S":           "L40S",
		"NVIDIA L40":            "L40",
		"NVIDIA A100-SXM4-40GB": "A100-40",
		"NVIDIA A100 80GB PCIe": "A100-80",
		"NVIDIA H100 80GB HBM3": "H100",
		"NVIDIA H200":           "H200",
		"NVIDIA GH200 480GB":    "GH200",
		"NVIDIA RTX PRO 6000 Blackwell Server Edition": "RTXPro6000",
		"NVIDIA GeForce RTX 3090":                      "RTX3090",
		"Quadro RTX 6000":                              "RTX6000",
		"NVIDIA RTX A6000":                             "RTXA6000",
		"  NVIDIA GeForce RTX 4090":                    "RTX4090",
	} {
		t.Run("a host with one "+name, func(t *testing.T) {
			o := resolveOffer(detected{cpuMillis: 8000, memoryBytes: 16 << 30, gpus: []gpuDevice{{"0", "GPU-a", gpuModel(name)}}}, Limits{})
			if got := o.capacity.GetGpuType(); got != want {
				t.Fatalf("offered GPU type %q, want the platform's name %q", got, want)
			}
		})
	}
}

func TestAWorkloadHostJoinsOnlyWithAReleaseThatCarriesTheRuntime(t *testing.T) {
	release := t.TempDir()
	bare := runtimeCheck(filepath.Join(release, "runtime"), "arm64")
	if bare.GetOk() || bare.GetSeverity() != severityError || bare.GetRemediation() == "" ||
		bare.GetMessage() != "this agent release carries no workload runtime for arm64 hosts" {
		t.Fatalf("a release with no runtime passed, or failed without saying why and what to do: %v", bare)
	}
	if err := os.MkdirAll(filepath.Join(release, "runtime", "3.12"), 0o755); err != nil {
		t.Fatal(err)
	}
	if complete := runtimeCheck(filepath.Join(release, "runtime"), "arm64"); !complete.GetOk() {
		t.Fatalf("an arm64 host whose release carries the runtime failed its check: %v", complete)
	}
}
