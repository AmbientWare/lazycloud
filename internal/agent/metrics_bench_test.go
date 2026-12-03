package agent

import (
	"os"
	"testing"
	"time"

	"github.com/AmbientWare/lazycloud/internal/cpu"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

func BenchmarkSampleContainer(b *testing.B) {
	dir, err := cgroupDir(os.Getpid())
	if err != nil {
		b.Skip(err)
	}
	source := &usageSource{cgroupDir: dir, pid: os.Getpid()}
	now := time.Now()
	_, prev := source.sample("c", nil, now, cpu.Topology{Threads: 2, Cores: 1}, nil)
	b.ResetTimer()
	for i := range b.N {
		var sample *hostproto.ContainerSample
		if sample, prev = source.sample("c", prev, now.Add(time.Duration(i+1)*time.Second), cpu.Topology{Threads: 2, Cores: 1}, nil); sample == nil {
			b.Fatal("no sample")
		}
	}
}

func TestParseGPUs(t *testing.T) {
	t.Parallel()
	gpus := gpuSamples(parseGPURows("GPU-1, NVIDIA L4, 37, 1024, 23034\nGPU-2, NVIDIA L4, [N/A], 0, 23034\n", 5))
	g := gpus["GPU-1"]
	if len(gpus) != 2 || g.GetUtilizationPercent() != 37 || g.GetMemoryUsedBytes() != 1024<<20 || g.GetName() != "NVIDIA L4" {
		t.Fatalf("gpus %v", gpus)
	}
}
