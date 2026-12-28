package execution

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/cpu"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

// Container is a container as callers see it.
type Container struct {
	ID       ContainerID
	App      string
	Function string
	Release  uuid.UUID
	// Version is the release's deployed version, nil for a working-tree
	// release.
	Version      *int
	State        ContainerState
	StopReason   *StopReason
	ExitMessage  *string
	Slots        int
	RunningTasks int
	CPUMillis    cpu.Millis
	MemoryBytes  int64
	CreatedAt    time.Time
	ReadyAt      *time.Time
	StoppedAt    *time.Time
	Kind         apitypes.WorkloadKind
	Purpose      ContainerPurpose
	ExitCode     *int
	GPUCount     int
	// Host is the name of the host the container was placed on.
	Host *string
	// ExpiresAt is when a container with a timeout stops unless it is used
	// again; nil while its pod's scale holds it.
	ExpiresAt *time.Time
	// Image is the image reference the release runs, empty when the
	// release names none.
	Image string
}

// ContainerFilter narrows a container listing by app name or by workload.
type ContainerFilter struct {
	Live     bool
	App      *string
	Workload *uuid.UUID
}

// ContainerPage is one page of containers, newest first.
type ContainerPage struct {
	Containers []Container
	Next       string
}

// ListContainers returns the workspace's containers newest first, only live
// ones or one app's or workload's when the filter says so.
func (e *Execution) ListContainers(ctx context.Context, workspace identity.WorkspaceID, filter ContainerFilter, limit int, cursor string) (ContainerPage, error) {
	before := uuid.Max
	if err := apitypes.DecodeCursor(cursor, &before); err != nil {
		return ContainerPage{}, err
	}
	size := database.PageSize[int32](limit)
	ids, err := e.containerIDs(ctx, workspace, filter, before, size+1)
	if err != nil {
		return ContainerPage{}, fmt.Errorf("list containers: %w", err)
	}
	page := ContainerPage{Containers: []Container{}}
	ids, more := database.Page(ids, size)
	if more {
		page.Next = apitypes.EncodeCursor(ids[len(ids)-1])
	}
	if len(ids) == 0 {
		return page, nil
	}
	if page.Containers, err = e.containerViews(ctx, workspace, ids); err != nil {
		return ContainerPage{}, err
	}
	return page, nil
}

func (e *Execution) containerIDs(ctx context.Context, workspace identity.WorkspaceID, filter ContainerFilter, before uuid.UUID, rows int32) ([]uuid.UUID, error) {
	ws := uuid.UUID(workspace)
	byWorkload := filter.App != nil || filter.Workload != nil
	switch {
	case filter.Live && byWorkload:
		return e.queries.LiveWorkloadContainerIDs(ctx, LiveWorkloadContainerIDsParams{
			Before: before, MaxRows: rows, WorkspaceID: ws, App: filter.App, WorkloadID: filter.Workload,
		})
	case filter.Live:
		return e.queries.LiveWorkspaceContainerIDs(ctx, LiveWorkspaceContainerIDsParams{WorkspaceID: ws, Before: before, MaxRows: rows})
	case byWorkload:
		return e.queries.WorkloadContainerIDs(ctx, WorkloadContainerIDsParams{
			Before: before, MaxRows: rows, WorkspaceID: ws, App: filter.App, WorkloadID: filter.Workload,
		})
	default:
		return e.queries.WorkspaceContainerIDs(ctx, WorkspaceContainerIDsParams{WorkspaceID: ws, Before: before, MaxRows: rows})
	}
}

// GetContainer reads a container of the workspace.
func (e *Execution) GetContainer(ctx context.Context, workspace identity.WorkspaceID, id ContainerID) (Container, error) {
	containers, err := e.containerViews(ctx, workspace, []uuid.UUID{uuid.UUID(id)})
	if err != nil {
		return Container{}, err
	}
	if len(containers) == 0 {
		return Container{}, apitypes.Missing(ErrNotFound, "container %s", id)
	}
	return containers[0], nil
}

func (e *Execution) containerViews(ctx context.Context, workspace identity.WorkspaceID, ids []uuid.UUID) ([]Container, error) {
	rows, err := e.queries.ContainerViews(ctx, ContainerViewsParams{Ids: ids, WorkspaceID: uuid.UUID(workspace)})
	if err != nil {
		return nil, fmt.Errorf("read containers: %w", err)
	}
	containers := make([]Container, len(rows))
	for n, row := range rows {
		containers[n] = containerFrom(row)
	}
	return containers, nil
}

func containerFrom(row ContainerViewsRow) Container {
	c := Container{
		ID: ContainerID(row.ID), App: row.AppName, Function: row.FunctionName, Release: row.ReleaseID,
		Version: row.Version, State: ContainerState(row.State), ExitMessage: row.ExitMessage,
		Slots: int(row.Slots), RunningTasks: int(row.Running), CPUMillis: row.CpuMillis, MemoryBytes: row.MemoryBytes,
		CreatedAt: row.CreatedAt, ReadyAt: row.ReadyAt, StoppedAt: row.StoppedAt,
		Kind: apitypes.WorkloadKind(row.Kind), Purpose: ContainerPurpose(row.Purpose), ExitCode: database.IntOf(row.ExitCode),
		GPUCount: int(row.GpuCount), Host: row.HostName, Image: row.Image,
		ExpiresAt: idleStop(row.KeepWarmSeconds, row.ActiveUntil, row.Held),
	}
	if row.StopReason != nil {
		r := StopReason(*row.StopReason)
		c.StopReason = &r
	}
	return c
}

func idleStop(keepWarm *int32, activeUntil *time.Time, held bool) *time.Time {
	if keepWarm == nil || held {
		return nil
	}
	return activeUntil
}

// StopContainer stops a container now. A pending one stops at once. A
// starting, ready or draining one drains, and its running attempts end as
// lost and retry by policy, so its host stops it without waiting for them.
// Planning starts a replacement when the release still has work; a pod's
// wake is not work once its container is stopped here.
func (e *Execution) StopContainer(ctx context.Context, caller Caller, workspace identity.WorkspaceID, id ContainerID) (Container, error) {
	err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		q := e.queries.WithTx(tx)
		if err := admitCaller(ctx, q, caller, workspace, id); err != nil {
			return err
		}
		return e.stopContainer(ctx, tx, workspace, id, stopCause{
			exit: "stopped by request", attempt: Failure{Kind: FailureLost, Message: "the container was stopped by request"},
		})
	})
	if err != nil {
		return Container{}, fmt.Errorf("stop container %s: %w", id, err)
	}
	return e.GetContainer(ctx, workspace, id)
}

type stopCause struct {
	exit     string
	attempt  Failure
	platform bool
}

func (e *Execution) stopContainer(ctx context.Context, tx pgx.Tx, workspace identity.WorkspaceID, id ContainerID, cause stopCause) error {
	q := e.queries.WithTx(tx)
	row, err := q.LockContainerInWorkspace(ctx, LockContainerInWorkspaceParams{ID: uuid.UUID(id), WorkspaceID: uuid.UUID(workspace)})
	if errors.Is(err, pgx.ErrNoRows) {
		return apitypes.Missing(ErrNotFound, "container %s", id)
	}
	if err != nil {
		return fmt.Errorf("lock container: %w", err)
	}
	return e.stopLocked(ctx, tx, lockedContainer{
		id: id, state: ContainerState(row.State), host: row.HostID, release: row.ReleaseID,
	}, cause)
}

type lockedContainer struct {
	id      ContainerID
	state   ContainerState
	host    *uuid.UUID
	release *uuid.UUID
	build   *uuid.UUID
}

func (e *Execution) stopLocked(ctx context.Context, tx pgx.Tx, c lockedContainer, cause stopCause) error {
	q := e.queries.WithTx(tx)
	id := uuid.UUID(c.id)
	if c.state != ContainerStopped && c.state != ContainerDraining {
		if err := q.EndWakeOfContainer(ctx, id); err != nil {
			return fmt.Errorf("end the pod's wake: %w", err)
		}
	}
	switch c.state {
	case ContainerStopped:
		return nil
	case ContainerPending:
		return e.containerExited(ctx, tx, c.id, ContainerExit{Reason: StopRequested, Message: cause.exit})
	case ContainerStarting, ContainerReady, ContainerDraining:
	}
	if err := q.DrainContainer(ctx, DrainContainerParams{ID: id, ExitMessage: &cause.exit}); err != nil {
		return fmt.Errorf("drain container: %w", err)
	}
	attempts, err := q.RunningAttemptsOnContainer(ctx, id)
	if err != nil {
		return fmt.Errorf("list running attempts: %w", err)
	}
	outcomes := make([]AttemptOutcome, len(attempts))
	for n, attempt := range attempts {
		outcomes[n] = AttemptOutcome{Attempt: AttemptID(attempt), State: AttemptLost, Failure: &cause.attempt, PlatformStopped: cause.platform}
	}
	if _, err := e.finishAttempts(ctx, tx, outcomes); err != nil {
		return err
	}
	return e.notifyStopped(ctx, tx, c.host, c.release, c.build)
}
