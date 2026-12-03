package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/moby/moby/client"

	"github.com/AmbientWare/lazycloud/internal/diskengine"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

const sleepAttemptFile = "sleep-attempt.json"

type sleepAttempt struct {
	ID     string        `json:"attempt_id"`
	BootID string        `json:"boot_id"`
	Gap    time.Duration `json:"gap_ns"`
}

func loadSleepAttempt(stateDir string) (sleepAttempt, error) {
	data, err := os.ReadFile(filepath.Join(stateDir, sleepAttemptFile)) //nolint:gosec // A file this package names.
	if errors.Is(err, os.ErrNotExist) {
		return sleepAttempt{}, nil
	}
	if err != nil {
		return sleepAttempt{}, fmt.Errorf("read the sleep attempt: %w", err)
	}
	var attempt sleepAttempt
	if err := json.Unmarshal(data, &attempt); err != nil {
		return sleepAttempt{}, fmt.Errorf("read the sleep attempt: %w", err)
	}
	return attempt, nil
}

func sleptSince(attempt sleepAttempt, bootID string, gap time.Duration) time.Duration {
	if attempt.ID == "" || attempt.BootID != bootID {
		return 0
	}
	if slept := gap - attempt.Gap; slept > sleepThreshold {
		return slept
	}
	return 0
}

func (a *Agent) prepareReserve(request *hostproto.PrepareReserve) {
	a.mu.Lock()
	a.reserveRequest = request.GetAttemptId()
	a.mu.Unlock()
	a.goOwned(func(ctx context.Context) {
		select {
		case a.reserveSlot <- struct{}{}:
		case <-ctx.Done():
			return
		}
		defer func() { <-a.reserveSlot }()
		a.mu.Lock()
		current := a.reserveRequest == request.GetAttemptId()
		a.mu.Unlock()
		if !current {
			return
		}
		ready := a.readyForReserve(ctx, request)
		if ready.GetRefused() != "" {
			a.log.Info("refusing to stop into the reserve", "attempt_id", request.GetAttemptId(), "reason", ready.GetRefused())
		} else {
			a.log.Info("ready to stop into the reserve", "attempt_id", request.GetAttemptId())
		}
		a.report(&hostproto.HostMessage{Body: &hostproto.HostMessage_ReserveReady{ReserveReady: ready}})
	})
}

func (a *Agent) readyForReserve(ctx context.Context, request *hostproto.PrepareReserve) *hostproto.ReserveReady {
	ready := &hostproto.ReserveReady{
		RequestId: request.GetRequestId(), AttemptId: request.GetAttemptId(), BootId: a.bootID, AgentVersion: a.cfg.Version,
	}
	a.mu.Lock()
	updating := a.updating || a.trial != ""
	a.mu.Unlock()
	if updating {
		ready.Refused, ready.Updating = "an agent update is in flight", true
		return ready
	}
	if request.GetGpus() > 0 {
		ready.Gpus = a.driverGPUs(ctx)
	}
	if refused := a.reserveBlocker(ctx); refused != "" {
		ready.Refused = refused
		return ready
	}
	attempt := sleepAttempt{ID: request.GetAttemptId(), BootID: a.bootID, Gap: a.clock.gap()}
	data, err := json.Marshal(attempt)
	if err == nil {
		err = hostproto.WriteFile(filepath.Join(a.cfg.StateDir, sleepAttemptFile), data, 0o600)
	}
	if err != nil {
		ready.Refused = "recording the sleep attempt failed: " + err.Error()
		return ready
	}
	a.mu.Lock()
	a.readyReserve = attempt
	a.mu.Unlock()
	return ready
}

func (a *Agent) reserveBlocker(ctx context.Context) string {
	a.mu.Lock()
	live := 0
	for _, c := range a.containers {
		if !c.hasExited() {
			live++
		}
	}
	a.mu.Unlock()
	if live > 0 {
		return fmt.Sprintf("containers still run here (%d)", live)
	}
	list, err := a.docker.ContainerList(ctx, client.ContainerListOptions{
		All: true, Filters: client.Filters{}.Add("label", labelHost+"="+a.identity.HostID),
	})
	if err != nil {
		return "listing containers failed: " + err.Error()
	}
	for _, summary := range list.Items {
		if summary.Labels[labelKind] == kindMount {
			return "a volume is mounted"
		}
	}
	if len(list.Items) > 0 {
		return fmt.Sprintf("containers remain in Docker (%d)", len(list.Items))
	}
	if leases, err := os.ReadDir(a.leaseDir()); err == nil && len(leases) > 0 {
		return "a disk lease is held"
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "listing disk leases failed: " + err.Error()
	}
	if a.diskErr == nil {
		disks, err := a.diskEngine.List(ctx)
		if err != nil {
			return "listing disks failed: " + err.Error()
		}
		if slices.ContainsFunc(disks, func(d diskengine.LocalDisk) bool { return d.Attached }) {
			return "a disk is attached"
		}
	}
	return ""
}

func (a *Agent) driverGPUs(ctx context.Context) int32 {
	found := int32(0)
	for _, gpu := range detectGPUs(ctx) {
		if slices.ContainsFunc(a.gpus, func(offered gpuDevice) bool { return offered.UUID == gpu.UUID }) {
			found++
		}
	}
	return found
}
