package compute

import (
	"github.com/AmbientWare/lazycloud/internal/cpu"
)

// DatabaseSize is a size a managed database is sold in. Its nodes run on
// database pool hosts, packed by CPU, memory, volume slots and IO.
type DatabaseSize struct {
	Name string
	// CPUMillis and MemoryBytes are what each node's container reserves;
	// memory is a hard limit, without swap.
	CPUMillis   cpu.Millis
	MemoryBytes int64
	// ListedMemoryBytes is the memory the size is described with.
	ListedMemoryBytes int64
	// IO is the io.max limit on each node's volume, which it takes from its
	// host's IO budget.
	IO IOLimit
}

// DatabaseSizes lists the sizes, smallest first.
func DatabaseSizes() []DatabaseSize {
	const mib = 1 << 20
	return []DatabaseSize{
		{Name: "small", CPUMillis: 1000, MemoryBytes: 6656 * mib, ListedMemoryBytes: 8 * gib, IO: IOLimit{IOPS: 1000, BytesPerSecond: 40 * mib}},
		{Name: "medium", CPUMillis: 2000, MemoryBytes: 13824 * mib, ListedMemoryBytes: 16 * gib, IO: IOLimit{IOPS: 2000, BytesPerSecond: 80 * mib}},
		{Name: "large", CPUMillis: 4000, MemoryBytes: 27 * gib, ListedMemoryBytes: 32 * gib, IO: IOLimit{IOPS: 3000, BytesPerSecond: 125 * mib}},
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
