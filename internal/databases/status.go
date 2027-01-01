package databases

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/control"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/storage"
)

type Phase string

const (
	PhaseCreating Phase = "creating"
	PhaseStarting Phase = "starting"
	PhaseReady    Phase = "ready"
	PhaseStopping Phase = "stopping"
	PhaseStopped  Phase = "stopped"
	PhaseFailed   Phase = "failed"
)

type Reason string

const (
	ReasonNone              Reason = ""
	ReasonWaitingForHost    Reason = "waiting_for_host"
	ReasonHostFailed        Reason = "host_failed"
	ReasonWaitingForDisk    Reason = "waiting_for_disk"
	ReasonPreviousContainer Reason = "previous_container_not_stopping"
	ReasonDiskLost          Reason = "disk_lost"
	ReasonDiskFailed        Reason = "disk_failed"
	ReasonStartFailed       Reason = "start_failed"
	ReasonRestoring         Reason = "restoring"
	ReasonPaymentRequired   Reason = "payment_required"
	ReasonContainerLimit    Reason = "container_limit"
	ReasonResizing          Reason = "resizing"
	ReasonEngineUnsupported Reason = "engine_unsupported"
	ReasonUpgrading         Reason = "upgrading"
)

type Status struct {
	Phase   Phase
	Reason  Reason
	Message string
	Since   *time.Time
	RetryAt *time.Time
}

func engineGone(engine string, major int32) string {
	return fmt.Sprintf("the platform no longer runs %s %d, so the database cannot start", engine, major)
}

func (d *Databases) runnableEngine(name string, major int32) (engine, error) {
	e, err := d.config.Images.at(apitypes.DatabaseEngine(name), major)
	if errors.Is(err, ErrNoEngineImage) {
		return engine{}, &apitypes.Error{Code: apitypes.Unsupported, Message: engineGone(name, major)}
	}
	return e, err
}

func upgradeMessage(f DatabaseFact) string {
	to := fmt.Sprintf("moving to %s %d: ", f.Engine, *f.UpgradeTo)
	switch {
	case Mode(f.Mode) == ModeCache:
		return to + "the cache restarts empty"
	case apitypes.DatabaseEngine(f.Engine) == apitypes.Valkey:
		return to + "the database stops, a backup is taken and it starts on the new version"
	}
	return to + "the database stops, a backup is taken and its data is converted"
}

// upgrading is false for an upgrade its owner has to act on, and once they
// stopped it.
func (f DatabaseFact) upgrading() bool {
	if f.UpgradeStep == nil {
		return false
	}
	step := upgradeStep(*f.UpgradeStep)
	return step != upgradeFailed && (step != upgradeConvert || control.WorkloadState(f.DesiredState) == control.WorkloadActive)
}

func (d *Databases) settled(f DatabaseFact) (Status, bool) {
	wanted := control.WorkloadState(f.DesiredState) == control.WorkloadActive
	lost := storage.BlockVolumeState(f.VolumeState) == storage.BlockVolumeLost
	ready := f.ContainerState == "ready" && !f.Superseded
	_, err := d.config.Images.at(apitypes.DatabaseEngine(f.Engine), f.MajorVersion)
	unsupported := errors.Is(err, ErrNoEngineImage)
	switch {
	case f.upgrading() && !lost && f.VolumeFailureCode == "":
		return Status{Phase: PhaseStarting, Reason: ReasonUpgrading, Message: upgradeMessage(f)}, false
	case !wanted && (f.ContainerID != nil || f.Draining):
		return Status{Phase: PhaseStopping}, true
	case !wanted:
		return Status{Phase: PhaseStopped}, true
	case lost:
		return Status{Phase: PhaseFailed, Reason: ReasonDiskLost, Message: ErrVolumeLost.Error()}, true
	case ready && f.VolumeFailureCode != "":
		return Status{Phase: PhaseReady, Reason: ReasonDiskFailed, Message: f.VolumeFailureMessage}, true
	case ready:
		return Status{Phase: PhaseReady}, true
	case unsupported:
		return Status{Phase: PhaseFailed, Reason: ReasonEngineUnsupported, Message: engineGone(f.Engine, f.MajorVersion)}, true
	case f.VolumeFailureCode != "":
		return Status{Phase: PhaseFailed, Reason: ReasonDiskFailed, Message: f.VolumeFailureMessage}, true
	case f.StartFailures >= execution.StartFailureLimit:
		return Status{Phase: PhaseFailed, Reason: ReasonStartFailed, Message: f.StartFailure}, true
	}
	if f.Served {
		return Status{Phase: PhaseStarting}, false
	}
	return Status{Phase: PhaseCreating}, false
}

func (d *Databases) statuses(ctx context.Context, facts []DatabaseFact) ([]Status, error) {
	out := make([]Status, len(facts))
	var starting []int
	var workloads []uuid.UUID
	for n, f := range facts {
		var done bool
		if out[n], done = d.settled(f); !done {
			starting = append(starting, n)
			workloads = append(workloads, f.WorkloadID)
		}
	}
	holds, err := d.execution.DatabaseStartHolds(ctx, workloads)
	if err != nil {
		return nil, err
	}
	var waitingForHost []uuid.UUID
	for _, n := range starting {
		if holds[facts[n].WorkloadID].Kind == execution.HoldHostWait {
			waitingForHost = append(waitingForHost, facts[n].ID)
		}
	}
	failures, err := compute.DatabaseHostFailures(ctx, d.pool, waitingForHost)
	if err != nil {
		return nil, err
	}
	refusals := map[uuid.UUID]error{}
	for _, n := range starting {
		f, s := facts[n], &out[n]
		hold, held := holds[f.WorkloadID]
		if !held {
			if f.ContainerID == nil {
				refusal, read := refusals[f.WorkspaceID]
				if !read {
					refusal = billing.AdmitStorage(ctx, d.pool, f.WorkspaceID)
					refusals[f.WorkspaceID] = refusal
				}
				switch {
				case apitypes.CodeOf(refusal) == apitypes.PaymentRequired:
					*s = Status{Phase: PhaseFailed, Reason: ReasonPaymentRequired, Message: refusal.Error()}
					continue
				case refusal != nil:
					return nil, fmt.Errorf("read whether the workspace can pay: %w", refusal)
				}
			}
			switch {
			case f.upgrading():
			case f.Superseded:
				s.Reason, s.Message = ReasonResizing, "the engine restarts at its new size"
			case f.StartFailures > 0:
				s.Reason, s.Message = ReasonStartFailed, f.StartFailure
			case f.RestoredFrom != nil && !f.Served:
				s.Reason, s.Message = ReasonRestoring, "starting from a backup; reads are slow until the disk has been read once"
			}
			continue
		}
		if !hold.Since.IsZero() {
			s.Since = &hold.Since
		}
		if f.upgrading() && hold.Kind != execution.HoldVolumeUnavailable {
			if hold.Message != "" {
				s.Message += "; " + hold.Message
			}
			continue
		}
		s.Message = hold.Message
		switch hold.Kind {
		case execution.HoldContainerLimit:
			s.Reason = ReasonContainerLimit
		case execution.HoldVolumeUnavailable:
			s.Phase, s.Reason = PhaseFailed, ReasonDiskFailed
		case execution.HoldOldContainer:
			s.Reason = ReasonPreviousContainer
		case execution.HoldVolumeWait:
			s.Reason = ReasonWaitingForDisk
		case execution.HoldHostWait:
			s.Reason = ReasonWaitingForHost
			if failure, failing := failures[f.ID]; failing {
				s.Reason, s.Message, s.Since, s.RetryAt = ReasonHostFailed, failure.Message, &failure.FailedAt, &failure.RetryAt
			}
		}
	}
	return out, nil
}
