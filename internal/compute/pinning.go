package compute

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

// CheckMachineServes refuses a spec pinned to a machine that does not exist,
// does not serve the workspace, or said it cannot run the spec. A machine
// that has not said, as one that has yet to connect, is not refused. A
// deployment pinned to a machine that exists waits for it while it is
// offline.
func CheckMachineServes(ctx context.Context, db DBTX, workspace uuid.UUID, spec apitypes.WorkloadSpec) error {
	_, _, err := machinePin(ctx, db, workspace, spec)
	return err
}

// CheckMachineRuns refuses a run pinned to a machine CheckMachineServes
// refuses or that cannot take work now: a run fails at once rather than
// waiting for the machine, and never falls back to other capacity. A run
// admitted just before the machine stops serving its workspace fails with
// the same refusal when execution stops or drains the machine's containers.
func CheckMachineRuns(ctx context.Context, db DBTX, workspace uuid.UUID, spec apitypes.WorkloadSpec) error {
	machine, row, err := machinePin(ctx, db, workspace, spec)
	if err != nil || machine == "" {
		return err
	}
	fresh := row.LastSeenAt != nil && time.Since(*row.LastSeenAt) < LivenessTimeout
	switch {
	case HostState(row.State) != HostOnline || !fresh:
		return &apitypes.Error{Code: apitypes.Conflict, Message: machineOffline(machine)}
	case Phase(row.Phase) != PhaseReady:
		return &apitypes.Error{Code: apitypes.Conflict, Message: notTakingWork(machine, row.Phase)}
	case CapacityState(row.CapacityState) != CapacityAvailable:
		return &apitypes.Error{Code: apitypes.Conflict, Message: notTakingWork(machine, row.CapacityState)}
	}
	return nil
}

// machinePin returns the machine spec pins and its host, or "" when spec
// pins none.
func machinePin(ctx context.Context, db DBTX, workspace uuid.UUID, spec apitypes.WorkloadSpec) (string, PinnedMachineRow, error) {
	if spec.Placement == nil || spec.Placement.Machine == nil || *spec.Placement.Machine == "" {
		return "", PinnedMachineRow{}, nil
	}
	machine := *spec.Placement.Machine
	row, err := New(db).PinnedMachine(ctx, PinnedMachineParams{WorkspaceID: workspace, Name: machine})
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
			"machine %q cannot run docker_enabled workloads; remove docker_enabled or the machine pin", machine)
	}
	return machine, row, nil
}

// machineOffline is why a run pinned to machine fails while the machine
// does not report.
func machineOffline(machine string) string {
	return fmt.Sprintf("machine %q is offline; runs pinned to it fail until it is ready", machine)
}

func notTakingWork[S ~string](machine string, state S) string {
	return fmt.Sprintf("machine %q is %s and takes no work; runs pinned to it fail until it is ready", machine, state)
}

// CheckMachineServes is CheckMachineServes over the owner's pool.
func (c *Compute) CheckMachineServes(ctx context.Context, workspace identity.WorkspaceID, spec apitypes.WorkloadSpec) error {
	return CheckMachineServes(ctx, c.pool, uuid.UUID(workspace), spec)
}
