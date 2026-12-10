package compute

import "github.com/AmbientWare/lazycloud/internal/billing"

func (c *Compute) DatabaseIOMax(instanceType, size string, volume IOLimit) (IOLimit, bool) {
	t, sold := CatalogTypeNamed(instanceType)
	s, sized := billing.DatabaseSizeNamed(size)
	if !sold || !sized || t.EBS.IOPS == 0 {
		return IOLimit{}, false
	}
	share := float64(c.fleet.DatabaseIOOversubscription) * float64(s.MemoryBytes) / float64(max(t.MemoryBytes, 1))
	return IOLimit{
		IOPS:           min(volume.IOPS, int64(share*float64(t.EBS.IOPS))),
		BytesPerSecond: min(volume.BytesPerSecond, int64(share*float64(t.EBS.BytesPerSecond))),
	}, true
}
