package compute

import (
	"github.com/AmbientWare/lazycloud/internal/cpu"
)

type DatabaseSize struct {
	Name        string
	CPUMillis   cpu.Millis
	MemoryBytes int64
}

func DatabaseSizes() []DatabaseSize {
	return []DatabaseSize{
		{Name: "xsmall", CPUMillis: 250, MemoryBytes: 2 * gib},
		{Name: "small", CPUMillis: 500, MemoryBytes: 4 * gib},
		{Name: "medium", CPUMillis: 1000, MemoryBytes: 8 * gib},
		{Name: "large", CPUMillis: 2000, MemoryBytes: 16 * gib},
		{Name: "xlarge", CPUMillis: 4000, MemoryBytes: 32 * gib},
	}
}

func DatabaseSizeNamed(name string) (DatabaseSize, bool) {
	for _, s := range DatabaseSizes() {
		if s.Name == name {
			return s, true
		}
	}
	return DatabaseSize{}, false
}

func (c *Compute) DatabaseIOMax(instanceType, size string, volume IOLimit) (IOLimit, bool) {
	t, sold := CatalogTypeNamed(instanceType)
	s, sized := DatabaseSizeNamed(size)
	if !sold || !sized || t.EBS.IOPS == 0 {
		return IOLimit{}, false
	}
	share := float64(c.fleet.DatabaseIOOversubscription) * float64(s.MemoryBytes) / float64(max(t.MemoryBytes, 1))
	return IOLimit{
		IOPS:           min(volume.IOPS, int64(share*float64(t.EBS.IOPS))),
		BytesPerSecond: min(volume.BytesPerSecond, int64(share*float64(t.EBS.BytesPerSecond))),
	}, true
}
