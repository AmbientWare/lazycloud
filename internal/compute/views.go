package compute

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/cpu"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

// Summary is where a workspace runs and what serves it.
type Summary struct {
	// AWSAccountID and ConnectionPhase are set when the workspace lives in
	// a connected account.
	AWSAccountID    string
	ConnectionPhase ConnectionPhase
	// Total, Ready, Pending and Degraded count the instances Instances lists
	// for the connection; all are zero on platform compute.
	Total    int
	Ready    int
	Pending  int
	Degraded int
	// HourlyMicros estimates what the connection's instances cost; nil on
	// platform compute.
	HourlyMicros  *int64
	WorkloadCount int
}

// WorkspaceSummary summarizes a workspace's compute.
func (c *Compute) WorkspaceSummary(ctx context.Context, workspace identity.WorkspaceID) (Summary, error) {
	row, err := c.queries.WorkspaceCompute(ctx, uuid.UUID(workspace))
	if err != nil {
		return Summary{}, fmt.Errorf("read compute summary: %w", err)
	}
	s := Summary{WorkloadCount: int(row.WorkloadCount)}
	if row.ConnectionID == nil {
		return s, nil
	}
	instances, err := c.instances(ctx, *row.ConnectionID, uuid.Max, math.MaxInt32)
	if err != nil {
		return Summary{}, err
	}
	s.AWSAccountID, s.ConnectionPhase = pick.Value(row.AwsAccountID), ConnectionPhase(pick.Value(row.ConnectionPhase))
	s.HourlyMicros = new(int64)
	for _, i := range instances {
		if i.Phase == PhaseDeleted {
			continue
		}
		s.Total++
		*s.HourlyMicros += i.HourlyMicros
		switch {
		case i.Phase == PhaseFailed || offline(i.Phase, i.Connected):
			s.Degraded++
		case i.Phase == PhaseReady:
			s.Ready++
		case i.Phase == PhaseRequested || i.Phase == PhaseProvisioning || i.Phase == PhaseBooting || i.Phase == PhaseJoining:
			s.Pending++
		}
	}
	return s, nil
}

// Workload is a deployed workload's size and machine pin.
type Workload struct {
	ID          uuid.UUID
	App         string
	Name        string
	Kind        string
	Machine     string
	CPUMillis   cpu.Millis
	MemoryBytes int64
	GPUs        []string
	GPUCount    int
}

// WorkloadCursor is the last workload of a page.
type WorkloadCursor struct {
	App  string `json:"a"`
	Name string `json:"n"`
}

// Workloads lists a workspace's deployed workloads by app and name after
// the cursor.
func (c *Compute) Workloads(ctx context.Context, workspace identity.WorkspaceID, after WorkloadCursor, limit int) ([]Workload, error) {
	rows, err := c.queries.ComputeWorkloads(ctx, ComputeWorkloadsParams{
		WorkspaceID: uuid.UUID(workspace), AfterApp: after.App, AfterName: after.Name, MaxRows: arith.ClampInt32(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("list compute workloads: %w", err)
	}
	out := make([]Workload, 0, len(rows))
	for _, row := range rows {
		spec := row.Spec
		w := Workload{
			ID: row.ID, App: row.App, Name: row.Name, Kind: row.Kind,
			CPUMillis: cpu.Millis(spec.Resources.CpuMillis), MemoryBytes: int64(spec.Resources.MemoryMib) << 20,
			GPUs: []string{},
		}
		if spec.Placement != nil && spec.Placement.Machine != nil {
			w.Machine = *spec.Placement.Machine
		}
		if spec.Resources.Gpu != nil {
			for _, g := range *spec.Resources.Gpu {
				w.GPUs = append(w.GPUs, string(g))
			}
		}
		if spec.Resources.GpuCount != nil {
			w.GPUCount = *spec.Resources.GpuCount
		}
		out = append(out, w)
	}
	return out, nil
}

// Instance is a connected account's cloud host.
type Instance struct {
	ID             HostID
	Connection     uuid.UUID
	Region         string
	Zone           string
	InstanceID     string
	InstanceType   string
	Market         Market
	Phase          Phase
	PhaseMessage   string
	PhaseAt        time.Time
	Failure        *Failure
	Connected      bool
	CapacityState  CapacityState
	CapacityReason string
	GPUType        string
	GPUCount       int
	CPUMillis      cpu.Millis
	MemoryBytes    int64
	LaunchAttempts int
	AgentVersion   string
	// HourlyMicros is what the instance costs an hour in its phase.
	HourlyMicros int64
	LaunchedAt   *time.Time
	CreatedAt    time.Time
}

// Lifecycle is the phase the instance's account is shown, and what it means.
func (i Instance) Lifecycle() (Lifecycle, string) {
	return lifecycleOf(i.Phase, i.PhaseMessage, i.Connected)
}

// Instances lists the cloud hosts of account's connection, newest first,
// before the cursor host id; none without a connection.
func (c *Compute) Instances(ctx context.Context, account identity.UserID, before *uuid.UUID, limit int) ([]Instance, error) {
	conn, err := c.queries.ConnectionOfAccount(ctx, uuid.UUID(account))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read connection: %w", err)
	}
	cursor := uuid.Max
	if before != nil {
		cursor = *before
	}
	return c.instances(ctx, conn.ID, cursor, limit)
}

func (c *Compute) instances(ctx context.Context, connection, before uuid.UUID, limit int) ([]Instance, error) {
	rows, err := c.queries.ConnectionInstances(ctx, ConnectionInstancesParams{
		ConnectionID: connection, BeforeID: before, MaxRows: arith.ClampInt32(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("list instances: %w", err)
	}
	out := make([]Instance, 0, len(rows))
	for _, row := range rows {
		i := Instance{
			ID: HostID(row.ID), Connection: connection, Region: row.Region, Zone: row.AvailabilityZone, InstanceID: pick.Value(row.InstanceID),
			InstanceType: row.InstanceType, Market: marketOf(row.Market), Phase: Phase(row.Phase),
			PhaseMessage: row.PhaseMessage, PhaseAt: row.PhaseAt, Connected: connected(row.State, row.LastSeenAt, time.Now()),
			CapacityState: CapacityState(row.CapacityState), CapacityReason: row.CapacityReason,
			GPUType: row.GpuType, GPUCount: int(row.GpuCount), CPUMillis: row.CpuMillis, MemoryBytes: row.MemoryBytes,
			LaunchAttempts: max(int(row.LaunchAttempts), 1), AgentVersion: row.AgentVersion,
			LaunchedAt: row.LaunchedAt, CreatedAt: row.CreatedAt,
			HourlyMicros: Phase(row.Phase).hourlyMicros(row.HourlyMicros, stoppedMicros(row.InstanceType, row.Region, row.HibernationConfigured)),
		}
		if row.Failure != nil {
			f := Failure(*row.Failure)
			i.Failure = &f
		}
		out = append(out, i)
	}
	return out, nil
}
