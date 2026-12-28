package compute

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/cpu"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

// CheckPlacement refuses a spec no host it may be placed on can run. One
// pinned to a machine is refused when the machine does not exist, does not
// serve the workspace, said it cannot run the spec or has room for fewer
// disks than the spec mounts, or joined with another architecture than the
// spec's image is built for. A machine that has not
// said, as one that has yet to connect, is not refused, and a deployment
// pinned to a machine that exists waits for it while it is offline. A spec
// pinned to no machine is refused when its image is built for an
// architecture only joined machines have.
func (c *Compute) CheckPlacement(ctx context.Context, workspace identity.WorkspaceID, spec apitypes.WorkloadSpec) error {
	machine, _, err := machinePin(ctx, c.pool, uuid.UUID(workspace), spec)
	if err != nil || machine != "" || spec.Image.ImageId == nil {
		return err
	}
	architecture, err := c.queries.ImageArchitecture(ctx, *spec.Image.ImageId)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("read image architecture: %w", err)
	}
	if architecture != "" && !slices.Contains(FleetArchitectures(false), architecture) {
		return apitypes.Invalid(
			"%s has an image built for %s, which only a joined %s machine runs; pin it to one with the machine option",
			spec.Name, architecture, architecture)
	}
	return nil
}

// CheckMachineRuns refuses a run pinned to a machine CheckPlacement
// refuses or that cannot take work now: a run fails at once rather than
// waiting for the machine, and never falls back to other capacity. A run
// admitted just before the machine stops serving its workspace fails with
// the same refusal when execution stops or drains the machine's containers.
func CheckMachineRuns(ctx context.Context, db DBTX, workspace uuid.UUID, spec apitypes.WorkloadSpec) error {
	machine, row, err := machinePin(ctx, db, workspace, spec)
	if err != nil || machine == "" {
		return err
	}
	switch {
	case !connected(row.State, row.LastSeenAt, time.Now()):
		return &apitypes.Error{Code: apitypes.Conflict, Message: machineOffline(machine)}
	case Phase(row.Phase) != PhaseReady:
		return &apitypes.Error{Code: apitypes.Conflict, Message: notTakingWork(machine, row.Phase)}
	case CapacityState(row.CapacityState) != CapacityAvailable:
		return &apitypes.Error{Code: apitypes.Conflict, Message: notTakingWork(machine, row.CapacityState)}
	}
	return nil
}

func CheckMachineRestores(ctx context.Context, db DBTX, workspace uuid.UUID, spec apitypes.WorkloadSpec, processor cpu.Processor) error {
	if processor == "" {
		return nil
	}
	machine, row, err := machinePin(ctx, db, workspace, spec)
	if err != nil || machine == "" || row.Processor == "" || cpu.Processor(row.Processor) == processor {
		return err
	}
	return &apitypes.Error{Code: apitypes.Conflict, Message: fmt.Sprintf(
		"machine %q cannot restore the snapshot: it was taken on another kind of processor (%s) than the machine has (%s); start a new container instead",
		machine, processor, row.Processor)}
}

func machinePin(ctx context.Context, db DBTX, workspace uuid.UUID, spec apitypes.WorkloadSpec) (string, PinnedMachineRow, error) {
	if spec.Placement == nil || spec.Placement.Machine == nil || *spec.Placement.Machine == "" {
		return "", PinnedMachineRow{}, nil
	}
	machine := *spec.Placement.Machine
	row, err := New(db).PinnedMachine(ctx, PinnedMachineParams{
		WorkspaceID: workspace, Name: machine, ImageID: pick.Value(spec.Image.ImageId),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		name, err := New(db).WorkspaceName(ctx, workspace)
		if err != nil {
			return "", row, fmt.Errorf("read workspace name: %w", err)
		}
		return "", row, apitypes.Invalid(
			"machine %q is not joined to this account or does not serve workspace %q", machine, name)
	}
	if err != nil {
		return "", row, fmt.Errorf("read pinned machine: %w", err)
	}
	if saidNo := row.RunsDocker != nil && !*row.RunsDocker; saidNo && pick.Value(spec.DockerEnabled) {
		return "", row, apitypes.Invalid(
			"machine %q cannot run workloads with docker; remove docker or the machine pin", machine)
	}
	if disks := len(pick.Value(spec.Disks)); row.LastSeenAt != nil && int(row.DiskSlots) < disks {
		return "", row, apitypes.Invalid(
			"machine %q has room for %d disks and %s mounts %d; give the machine a data volume at %s of %d GiB or more and restart its agent, or remove the machine pin",
			machine, row.DiskSlots, spec.Name, disks, hostproto.DataRoot, hostproto.DataVolumeBytes(disks)/gib)
	}
	if row.Architecture != "" && row.ImageArchitecture != "" && row.Architecture != row.ImageArchitecture {
		return "", row, apitypes.Invalid(
			"machine %q is %s and the image is built for %s; set the image's architecture to %s or pin an %s machine",
			machine, row.Architecture, row.ImageArchitecture, row.Architecture, row.ImageArchitecture)
	}
	return machine, row, nil
}

func machineOffline(machine string) string {
	return fmt.Sprintf("machine %q is offline; tasks pinned to it fail until it is ready", machine)
}

func notTakingWork[S ~string](machine string, state S) string {
	return fmt.Sprintf("machine %q is %s and takes no work; tasks pinned to it fail until it is ready", machine, state)
}
