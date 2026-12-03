package agent

import (
	"context"
	"fmt"
	"strings"

	systemd "github.com/coreos/go-systemd/v22/dbus"
	"github.com/godbus/dbus/v5"
	containertypes "github.com/moby/moby/api/types/container"
)

func (a *Agent) workloadSlice(container string) string {
	return a.slicePrefix() + strings.ReplaceAll(container, "-", "") + ".slice"
}

func (a *Agent) slicePrefix() string {
	return "lazycloud-workloads-" + strings.ReplaceAll(a.identity.HostID, "-", "") + "_"
}

func (v *volumes) systemd(ctx context.Context) (*systemd.Conn, error) {
	v.mu.Lock()
	conn := v.bus
	v.mu.Unlock()
	if conn != nil && conn.Connected() {
		return conn, nil
	}
	fresh, err := systemd.NewWithContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("connect to systemd: %w", err)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.bus != conn {
		fresh.Close()
		return v.bus, nil
	}
	v.bus = fresh
	if conn != nil {
		conn.Close()
	}
	return fresh, nil
}

func (v *volumes) close() {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.bus != nil {
		v.bus.Close()
		v.bus = nil
	}
}

func (v *volumes) startSlice(ctx context.Context, name string, budget containertypes.Resources) error {
	conn, err := v.systemd(ctx)
	if err != nil {
		return err
	}
	done := make(chan string, 1)
	properties := []systemd.Property{
		systemd.PropDescription("LazyCloud container and its volume mounts"),
		{Name: "MemoryMax", Value: dbus.MakeVariant(uint64(budget.Memory))}, //nolint:gosec // Memory limits are positive.
		{Name: "CPUWeight", Value: dbus.MakeVariant(cpuWeight(budget.CPUShares))},
	}
	if _, err := conn.StartTransientUnitContext(ctx, name, "fail", properties, done); err != nil {
		return fmt.Errorf("create slice %s: %w", name, err)
	}
	return awaitJob(ctx, "create slice "+name, done)
}

func (v *volumes) stopSlices(ctx context.Context, names ...string) error {
	if len(names) == 0 {
		return nil
	}
	conn, err := v.systemd(ctx)
	if err != nil {
		return err
	}
	for _, name := range names {
		done := make(chan string, 1)
		if _, err := conn.StopUnitContext(ctx, name, "fail", done); err != nil {
			return fmt.Errorf("stop slice %s: %w", name, err)
		}
		if err := awaitJob(ctx, "stop slice "+name, done); err != nil {
			return err
		}
	}
	return nil
}

func awaitJob(ctx context.Context, what string, done <-chan string) error {
	select {
	case result := <-done:
		if result != "done" {
			return fmt.Errorf("%s: the job ended %s", what, result)
		}
		return nil
	case <-ctx.Done():
		return fmt.Errorf("%s: %w", what, ctx.Err())
	}
}

func (v *volumes) hostSlices(ctx context.Context) ([]string, error) {
	conn, err := v.systemd(ctx)
	if err != nil {
		return nil, err
	}
	units, err := conn.ListUnitsByPatternsContext(ctx, nil, []string{v.a.slicePrefix() + "*.slice"})
	if err != nil {
		return nil, fmt.Errorf("list container slices: %w", err)
	}
	names := make([]string, len(units))
	for i, unit := range units {
		names[i] = unit.Name
	}
	return names, nil
}

// cpuWeight is the cgroup v2 CPU weight runc gives a container with shares.
func cpuWeight(shares int64) uint64 {
	if shares < 2 {
		shares = 2
	}
	return uint64(1 + (shares-2)*9999/262142)
}
