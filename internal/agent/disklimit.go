package agent

import (
	"fmt"

	"github.com/moby/moby/api/types/system"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

// detectDiskQuota reports whether Docker can limit a container's writable
// layer: overlay2 enforces --storage-opt size only on XFS with project
// quotas. Other hosts run without the limit, and say so once at startup.
func detectDiskQuota(info system.Info) bool {
	if info.Driver != "overlay2" {
		return false
	}
	for _, kv := range info.DriverStatus {
		if kv[0] == "Backing Filesystem" {
			return kv[1] == "xfs"
		}
	}
	return false
}

func (a *Agent) diskLimit(r *hostproto.Resources) map[string]string {
	if !a.diskQuota || r.GetDiskLimitBytes() <= 0 {
		return nil
	}
	return map[string]string{"size": fmt.Sprintf("%d", r.GetDiskLimitBytes())}
}
