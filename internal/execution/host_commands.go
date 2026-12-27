package execution

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/cpu"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/pick"
	"github.com/AmbientWare/lazycloud/internal/storage"
)

const cancelDerivedAfterEnd = 10 * time.Minute

// StartCommand asks a host to start a container it was assigned.
type StartCommand struct {
	Container     ContainerID
	Workspace     identity.WorkspaceID
	WorkspaceName string
	Source        storage.Digest
	Changes       *storage.Digest
	Spec          apitypes.WorkloadSpec
	Slots         int
	CPUMillis     cpu.Millis
	MemoryBytes   int64
	// MountReserveBytes is the part of MemoryBytes the container's volume
	// mounters take.
	MountReserveBytes int64
	// CPULimitMillis and MemoryLimitBytes are the ceilings above the
	// reservations.
	CPULimitMillis   cpu.Millis
	MemoryLimitBytes int64
	Purpose          ContainerPurpose
	Workload         uuid.UUID
	Kind             apitypes.WorkloadKind
	// Command replaces the pod's command for an instance.
	Command []string
	Network NetworkPolicy
	// Traceparent is the trace of the decision that created the container.
	Traceparent string
	// AssignedAt is when placement gave the container this host.
	AssignedAt *time.Time
	Database   *DatabaseStart
}

type DatabaseStart struct {
	Engine       apitypes.DatabaseEngine
	MajorVersion int32
	HasVolume    bool
	EngineUID    uint32
	HostType     string
	Volume       compute.IOLimit
}

// StopCommand asks a host to stop a container.
type StopCommand struct {
	Container ContainerID
	// Grace is how long the container may take to finish its work; zero
	// leaves the host's default.
	Grace time.Duration
}

// CancelCommand asks a host to kill the slot running an attempt that
// already ended.
type CancelCommand struct {
	Container ContainerID
	Attempt   AttemptID
}

// HostCommands are the commands durable state implies for a host. They are
// derived again after every wake and reconnect, so hosts apply them
// idempotently.
type HostCommands struct {
	Start    []StartCommand
	Stop     []StopCommand
	Cancel   []CancelCommand
	Snapshot []SnapshotCommand
	Publish  []PublishCommand
	Network  []NetworkCommand
	Changes  []ChangesCommand
}

// HostCommands derives the host's commands: start every container assigned
// to it that is starting, stop every draining container without running
// attempts, and kill slots whose attempts were recently cancelled or timed
// out.
func (e *Execution) HostCommands(ctx context.Context, host compute.HostID) (HostCommands, error) {
	var out HostCommands
	starting, err := e.queries.StartingContainersOnHost(ctx, host.Ref())
	if err != nil {
		return out, fmt.Errorf("list starting containers: %w", err)
	}
	for _, row := range starting {
		spec := row.Spec
		var source storage.Digest
		copy(source[:], row.SourceSha256)
		var changes *storage.Digest
		if row.ChangesSha256 != nil {
			changes = new(storage.Digest(row.ChangesSha256))
		}
		memory, memoryLimit := row.MemoryBytes, memoryLimitMiB(spec.Resources)<<20
		var db *DatabaseStart
		if row.Database {
			if row.DatabaseEngineUid < 0 {
				return out, fmt.Errorf("container %s: database engine uid %d is negative", row.ID, row.DatabaseEngineUid)
			}
			memoryLimit = memory
			db = &DatabaseStart{
				Engine: apitypes.DatabaseEngine(row.DatabaseEngine), MajorVersion: row.DatabaseMajorVersion, HasVolume: row.DatabaseVolume,
				EngineUID: uint32(row.DatabaseEngineUid),
				HostType:  row.HostInstanceType, Volume: compute.IOLimit{IOPS: row.VolumeIops, BytesPerSecond: row.VolumeThroughput << 20},
			}
		}
		out.Start = append(out.Start, StartCommand{
			Container: ContainerID(row.ID), Workspace: identity.WorkspaceID(row.WorkspaceID), WorkspaceName: row.WorkspaceName,
			Source: source, Changes: changes, Spec: spec, Slots: int(row.Slots),
			CPUMillis: row.CpuMillis, MemoryBytes: memory, MountReserveBytes: mountReserve(row.Mounters),
			CPULimitMillis:   cpuLimitMillis(spec.Resources),
			MemoryLimitBytes: memoryLimit,
			Purpose:          ContainerPurpose(row.Purpose), Workload: row.WorkloadID, Kind: apitypes.WorkloadKind(row.WorkloadKind),
			Command: row.Command, Network: NetworkPolicy{Block: row.BlockNetwork, Allow: row.AllowList},
			Traceparent: pick.Value(row.Traceparent), AssignedAt: row.AssignedAt, Database: db,
		})
	}
	idle, err := e.queries.IdleDrainingContainersOnHost(ctx, IdleDrainingContainersOnHostParams{
		HostID: host.Ref(), DatabaseGraceSeconds: int32(DatabaseStopGrace.Seconds()),
	})
	if err != nil {
		return out, fmt.Errorf("list idle draining containers: %w", err)
	}
	for _, row := range idle {
		out.Stop = append(out.Stop, StopCommand{Container: ContainerID(row.ID), Grace: time.Duration(row.GraceSeconds) * time.Second})
	}
	ended, err := e.queries.EndedAttemptsOnHost(ctx, EndedAttemptsOnHostParams{
		HostID: host.Ref(), WithinSeconds: cancelDerivedAfterEnd.Seconds(),
	})
	if err != nil {
		return out, fmt.Errorf("list ended attempts: %w", err)
	}
	for _, row := range ended {
		out.Cancel = append(out.Cancel, CancelCommand{Container: ContainerID(row.ContainerID), Attempt: AttemptID(row.ID)})
	}
	if err := e.workloadCommands(ctx, host, &out); err != nil {
		return out, err
	}
	if err := e.changesCommands(ctx, host, &out); err != nil {
		return out, err
	}
	return out, nil
}

const (
	cpuBurstMillis     = cpu.Millis(8_000)
	memoryBurstFactor  = 4
	memoryBurstFloorMi = 1024
	memoryBurstCapMi   = 8192
)

func mountReserve(mounters int32) int64 {
	return int64(mounters) * hostproto.MounterMemoryBytes
}

func cpuLimitMillis(r apitypes.Resources) cpu.Millis {
	if r.CpuLimitMillis != nil {
		return cpu.Millis(*r.CpuLimitMillis)
	}
	return cpu.Millis(r.CpuMillis) + cpuBurstMillis
}

func memoryLimitMiB(r apitypes.Resources) int64 {
	if r.MemoryLimitMib != nil {
		return int64(*r.MemoryLimitMib)
	}
	reserved := int64(r.MemoryMib)
	return min(max(reserved*memoryBurstFactor, reserved+memoryBurstFloorMi), reserved+memoryBurstCapMi)
}

// LiveImagesOnHost lists the image references the host's live containers
// were started with.
func (e *Execution) LiveImagesOnHost(ctx context.Context, host compute.HostID) ([]string, error) {
	ids, err := e.queries.LiveImagesOnHost(ctx, host.Ref())
	if err != nil {
		return nil, fmt.Errorf("list live images on host: %w", err)
	}
	return ids, nil
}

// RecordImageReference records the image reference container is started
// with on host, before its start is sent. It reports false when the
// container no longer starts there.
func (e *Execution) RecordImageReference(ctx context.Context, host compute.HostID, container ContainerID, reference string) (bool, error) {
	n, err := e.queries.RecordImageReference(ctx, RecordImageReferenceParams{ID: uuid.UUID(container), HostID: host.Ref(), Reference: &reference})
	if err != nil {
		return false, fmt.Errorf("record image reference: %w", err)
	}
	return n == 1, nil
}

// ContainerWorkload returns the workspace and workload of a container of a
// release the host runs; false when the host runs no such container.
func (e *Execution) ContainerWorkload(ctx context.Context, host compute.HostID, container ContainerID) (identity.WorkspaceID, uuid.UUID, bool, error) {
	row, err := e.queries.ContainerWorkload(ctx, ContainerWorkloadParams{ID: uuid.UUID(container), HostID: host.Ref()})
	if errors.Is(err, pgx.ErrNoRows) {
		return identity.WorkspaceID{}, uuid.UUID{}, false, nil
	}
	if err != nil {
		return identity.WorkspaceID{}, uuid.UUID{}, false, fmt.Errorf("read container workload: %w", err)
	}
	return identity.WorkspaceID(row.WorkspaceID), row.WorkloadID, true, nil
}

const maxVolumePeers = 8

// VolumePeers lists the peer addresses of the other online hosts of host's region that run a live
// container of workspace and serve a volume cache, at most maxVolumePeers,
// those with the newest container of the workspace first.
func (e *Execution) VolumePeers(ctx context.Context, host compute.HostID, workspace identity.WorkspaceID) ([]string, error) {
	peers, err := e.queries.VolumePeers(ctx, VolumePeersParams{WorkspaceID: uuid.UUID(workspace), HostID: uuid.UUID(host), MaxPeers: maxVolumePeers})
	if err != nil {
		return nil, fmt.Errorf("list volume peers: %w", err)
	}
	return peers, nil
}

// ContainerImage returns the workspace of a live container on host and the
// image reference it was started with, or false when the host runs no such
// container.
func (e *Execution) ContainerImage(ctx context.Context, host compute.HostID, container ContainerID) (identity.WorkspaceID, string, bool, error) {
	row, err := e.queries.ContainerImage(ctx, ContainerImageParams{ID: uuid.UUID(container), HostID: host.Ref()})
	if errors.Is(err, pgx.ErrNoRows) {
		return identity.WorkspaceID{}, "", false, nil
	}
	if err != nil {
		return identity.WorkspaceID{}, "", false, fmt.Errorf("read container image: %w", err)
	}
	return identity.WorkspaceID(row.WorkspaceID), row.Reference, true, nil
}
