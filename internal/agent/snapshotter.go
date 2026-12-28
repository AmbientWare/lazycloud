package agent

import (
	"context"
	"fmt"
	"os/exec"

	"github.com/AmbientWare/lazycloud/internal/imagefs/layersource"
)

func (a *Agent) replaceSnapshotter(ctx context.Context) error {
	list, err := a.hostContainers(ctx, false)
	if err != nil {
		return err
	}
	attached := false
	if a.diskErr == nil {
		disks, err := a.diskEngine.List(ctx)
		if err != nil {
			return fmt.Errorf("list local disks: %w", err)
		}
		for _, d := range disks {
			attached = attached || d.Mountpoint != ""
		}
	}
	if len(list) > 0 || attached {
		return nil
	}
	if changed, err := layersource.Install(a.cfg.Executable); err != nil || !changed {
		return err
	}
	// The unit is Type=notify, so the restart returns once it serves.
	if out, err := exec.CommandContext(ctx, "systemctl", "restart", layersource.Unit).CombinedOutput(); err != nil {
		return fmt.Errorf("restart the snapshotter: %w: %s", err, out)
	}
	a.log.Info("replaced the snapshotter with the release's")
	return nil
}
