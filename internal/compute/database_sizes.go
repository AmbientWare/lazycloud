package compute

import (
	"github.com/AmbientWare/lazycloud/internal/cpu"
)

// DatabaseSize is a size a managed database is sold in. Each database runs
// alone on one on-demand host of the size's instance type.
type DatabaseSize struct {
	Name         string
	InstanceType string
	// CPUMillis and MemoryBytes are what the database's container reserves:
	// every core of the host, and memory a host of the type has left for
	// containers.
	CPUMillis   cpu.Millis
	MemoryBytes int64
	// InstanceMemoryBytes is the memory of the instance, as the size is
	// described to customers.
	InstanceMemoryBytes int64
}

const databaseMemoryStep = 512 << 20

// DatabaseSizes lists the sizes, smallest first. A size is a name and a
// fleet catalog type; its CPU and memory follow from the type.
func DatabaseSizes() []DatabaseSize {
	rows := []struct{ name, instanceType string }{
		{"small", "m7i.large"},
		{"medium", "m7i.xlarge"},
		{"large", "m7i.2xlarge"},
	}
	sizes := make([]DatabaseSize, 0, len(rows))
	for _, r := range rows {
		t, sold := CatalogTypeNamed(r.instanceType)
		if !sold {
			continue
		}
		usable := t.Usable(0)
		sizes = append(sizes, DatabaseSize{
			Name: r.name, InstanceType: t.Name, CPUMillis: usable.CPUMillis,
			MemoryBytes:         usable.MemoryBytes / databaseMemoryStep * databaseMemoryStep,
			InstanceMemoryBytes: t.MemoryBytes,
		})
	}
	return sizes
}

func DatabaseSizeNamed(name string) (DatabaseSize, bool) {
	for _, s := range DatabaseSizes() {
		if s.Name == name {
			return s, true
		}
	}
	return DatabaseSize{}, false
}
