package compute

import (
	"github.com/AmbientWare/lazycloud/internal/cpu"
)

// DatabaseSize is a size a managed database is sold in. Its nodes run on
// database pool hosts, packed by CPU, memory and volume slots.
type DatabaseSize struct {
	Name string
	// CPUMillis and MemoryBytes are what each node's container reserves;
	// memory is a hard limit, without swap.
	CPUMillis   cpu.Millis
	MemoryBytes int64
}

// DatabaseSizes lists the sizes, smallest first. Each has a CPU for every
// 8 GiB of memory, as the pool's hosts do.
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

// DatabaseIOMax is the io.max of a node of size on a host of type t: ratio
// times the size's share of the host's memory, of the host's EBS baseline,
// and at most what its volume is provisioned for. Packing by memory keeps
// a host's nodes within ratio times its baseline together.
func DatabaseIOMax(t CatalogType, size DatabaseSize, ratio int64, volume IOLimit) IOLimit {
	share := float64(ratio) * float64(size.MemoryBytes) / float64(max(t.MemoryBytes, 1))
	return IOLimit{
		IOPS:           min(volume.IOPS, int64(share*float64(t.EBS.IOPS))),
		BytesPerSecond: min(volume.BytesPerSecond, int64(share*float64(t.EBS.BytesPerSecond))),
	}
}

// DatabaseIOMax is the io.max of a node of the named size on a host of the
// named type whose volume is provisioned for volume, and whether the type
// and size are known.
func (c *Compute) DatabaseIOMax(instanceType, size string, volume IOLimit) (IOLimit, bool) {
	t, sold := CatalogTypeNamed(instanceType)
	s, sized := DatabaseSizeNamed(size)
	if !sold || !sized || t.EBS.IOPS == 0 {
		return IOLimit{}, false
	}
	return DatabaseIOMax(t, s, c.fleet.DatabaseIOOversubscription, volume), true
}
