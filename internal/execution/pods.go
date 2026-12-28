package execution

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

// PlanPods decides how many serve containers each pod release needs, under
// the planning lock, so counts hold across scheduler replicas:
//
//   - A scaled pod holds its count.
//   - Otherwise an active pod runs none while parked, one always when
//     keep_warm is -1, and one while it is woken or a container of it is
//     still warm.
//   - A wake asks for a container until a connection holds one. From then
//     the connection's lease and the container's keep-warm window decide how
//     long it runs. A wake no connection meets ends after podWakeWindow, or
//     when StopContainer stops the pod's container, so a stop is final until
//     the next wake.
//   - A replaced release keeps the containers the pod still asks for until
//     the active release has a ready one, and while one of them is warm it
//     wakes the pod for the active release.
//   - A disk has one holder, so a pod with one runs at most one container
//     per release. The active release starts its container beside the
//     replaced one, which keeps the disk until that container has its image
//     and waits for nothing but the disk. Then the replaced one stops and
//     its host saves the disk for the other to take.
//   - A release at the start failure limit runs none until RetryStarts
//     retries it. While the active release is there without ever having
//     turned ready, the release that last ran runs in its place, with the
//     disk.
//   - A database has one writer, so its replaced release stops at once, its
//     active release starts a container only when the database has no
//     other, and no release runs in place of one that cannot start: it
//     gives up its host.
//
// Containers above the count drain, idle ones first.
func (e *Execution) PlanPods(ctx context.Context, logger *slog.Logger) (PlanResult, error) {
	var standby map[uuid.UUID]bool
	return planReleases(ctx, e, logger,
		func(ctx context.Context, q *Queries, after uuid.UUID) ([]PodReleasesRow, error) {
			rows, err := q.PodReleases(ctx, PodReleasesParams{
				AfterID: after, BatchSize: planningBatch, StartFailureLimit: StartFailureLimit, WakeSeconds: podWakeWindow.Seconds(),
			})
			if err != nil {
				return nil, err
			}
			var starting []uuid.UUID
			for _, row := range rows {
				if row.Database && podStarts(row) {
					starting = append(starting, row.ReleaseShape.ID)
				}
			}
			roles, err := q.SettledDatabaseRoles(ctx, starting)
			if err != nil {
				return nil, fmt.Errorf("settle the roles of database releases: %w", err)
			}
			standby = make(map[uuid.UUID]bool, len(roles))
			for _, role := range roles {
				standby[role.ReleaseID] = role.Standby
			}
			return rows, nil
		},
		func(r PodReleasesRow) ReleaseShape { return r.ReleaseShape },
		func(ctx context.Context, tx pgx.Tx, row PodReleasesRow, plan *releasePlan) error {
			return e.planPod(ctx, tx, row, standby, plan)
		})
}

func podStarts(row PodReleasesRow) bool {
	active := int(row.Pending + row.Starting + row.Ready)
	return active < podDesired(row, active) && (!row.Database || int(row.WorkloadLive) <= active)
}

func (e *Execution) planPod(ctx context.Context, tx pgx.Tx, row PodReleasesRow, standby map[uuid.UUID]bool, plan *releasePlan) error {
	shape := row.ReleaseShape
	if shape.CpuMillis <= 0 || shape.MemoryBytes <= 0 {
		return errors.New("release spec has no resources")
	}
	q := e.queries.WithTx(tx)
	switch {
	case row.Woken && row.Leased && (row.Active || row.Fallback):
		if err := q.MeetPodWake(ctx, row.WorkloadID); err != nil {
			return fmt.Errorf("meet the wake of pod %s: %w", row.WorkloadID, err)
		}
		row.Woken = false
	case !row.Active && !row.Stopping && !row.Fallback && row.Warm > 0 && !row.ActiveReady && !row.Woken && !row.Parked:
		if err := q.WakePod(ctx, row.WorkloadID); err != nil {
			return fmt.Errorf("wake pod %s for its new release: %w", row.WorkloadID, err)
		}
		if err := database.Notify(ctx, tx, database.ChannelExecution, shape.ID.String()); err != nil {
			return err
		}
		row.Woken = true
	}
	active := int(row.Pending + row.Starting + row.Ready)
	desired := podDesired(row, active)
	if active < desired {
		if !podStarts(row) {
			return nil
		}
		create := shape.create(row.WorkspaceID, 1)
		if row.Database {
			role, live := standby[shape.ID]
			if !live {
				return nil
			}
			create.RateClass = string(billing.DatabaseClass(role))
			plan.database = true
		}
		if !row.AlwaysOn {
			create.KeepWarmSeconds = new(row.KeepWarmSeconds)
		}
		create.BlockNetwork, create.AllowList = row.BlockNetwork, row.AllowList
		return e.start(ctx, tx, plan, shape, create, nil, desired-active, scaleUpFor(active+int(row.Draining) == 0))
	}
	return e.trim(ctx, tx, plan, active-desired, row.Pending, e.drainExcess(ctx, tx, plan))
}

func podDesired(row PodReleasesRow, active int) int {
	if row.Stopping || row.GaveUp {
		return 0
	}
	oneHolder := row.HasDisks || row.Database
	limit := max(int(row.MaxContainers), 1)
	if oneHolder {
		limit = 1
	}
	asked := min(int(row.Warm), limit)
	switch {
	case row.Replicas != nil && oneHolder:
		asked = min(int(*row.Replicas), limit)
	case row.Replicas != nil:
		asked = int(*row.Replicas)
	case row.Parked:
		asked = 0
	case row.AlwaysOn, row.Woken:
		asked = max(asked, 1)
	}
	switch {
	case row.Active, row.Fallback:
		return asked
	case row.ActiveReady, row.Database, row.HasDisks && row.ActiveAwaitsDisk:
		return 0
	case row.HasDisks:
		return min(int(row.Ready), asked)
	}
	return min(active, asked)
}

// AwaitDisk records that storage refused container, starting on host, a disk
// another container holds. The host asks for a disk once it has the image,
// so from here the container waits for nothing else and PlanPods has the
// holder give the disk up.
func (e *Execution) AwaitDisk(ctx context.Context, host compute.HostID, container ContainerID) error {
	err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		release, err := e.queries.WithTx(tx).RecordDiskWait(ctx, RecordDiskWaitParams{ID: uuid.UUID(container), HostID: host.Ref()})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return database.Notify(ctx, tx, database.ChannelExecution, release.String())
	})
	if err != nil {
		return fmt.Errorf("record the disk wait of container %s: %w", container, err)
	}
	return nil
}

func BillDatabaseNode(ctx context.Context, tx pgx.Tx, workload uuid.UUID, standby bool) error {
	err := New(tx).SetServeContainersRateClass(ctx, SetServeContainersRateClassParams{
		WorkloadID: &workload, RateClass: string(billing.DatabaseClass(standby)),
	})
	if err != nil {
		return fmt.Errorf("bill the containers of database workload %s by role: %w", workload, err)
	}
	return nil
}

func billingModels(models []string) []billing.GPUType {
	out := make([]billing.GPUType, len(models))
	for n, m := range models {
		out[n] = billing.GPUType(m)
	}
	return out
}

func (e *Execution) lockPod(ctx context.Context, q *Queries, workspace identity.WorkspaceID, workload uuid.UUID) (PodWorkloadRow, error) {
	if err := q.LockWorkload(ctx, workload); err != nil {
		return PodWorkloadRow{}, fmt.Errorf("lock pod: %w", err)
	}
	row, err := q.PodWorkload(ctx, PodWorkloadParams{ID: workload, WorkspaceID: uuid.UUID(workspace)})
	if errors.Is(err, pgx.ErrNoRows) {
		return row, apitypes.Missing(ErrNotFound, "pod %s", workload)
	}
	if err != nil {
		return row, fmt.Errorf("read pod: %w", err)
	}
	return row, nil
}

// ScalePod holds an active pod at containers.
func (e *Execution) ScalePod(ctx context.Context, workspace identity.WorkspaceID, workload uuid.UUID, containers int) error {
	err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		q := e.queries.WithTx(tx)
		row, err := e.lockPod(ctx, q, workspace, workload)
		if err != nil {
			return err
		}
		refusal := Refusal(row.AppName, row.Name, row.AppState, row.DesiredState)
		switch {
		case row.Kind != string(apitypes.WorkloadKindPod):
			return apitypes.Invalid("only pods scale; functions and endpoints follow their autoscaler")
		case refusal != nil:
			return refusal
		case row.HasDisks && containers > 1:
			return apitypes.Invalid("a pod with a disk runs one container; scale it to 0 or 1")
		case containers == 0 && row.AlwaysOn:
			return apitypes.Invalid("an always-on pod cannot be scaled to zero")
		}
		if err := admitScale(ctx, tx, q, workspace, row, containers); err != nil {
			return err
		}
		if err := q.SetPodReplicas(ctx, SetPodReplicasParams{WorkloadID: workload, Replicas: new(arith.ClampInt32(containers))}); err != nil {
			return fmt.Errorf("set replicas: %w", err)
		}
		if row.ActiveReleaseID == nil {
			return nil
		}
		return database.Notify(ctx, tx, database.ChannelExecution, row.ActiveReleaseID.String())
	})
	if err != nil {
		return fmt.Errorf("scale pod: %w", err)
	}
	return nil
}

func admitScale(ctx context.Context, tx pgx.Tx, q *Queries, workspace identity.WorkspaceID, row PodWorkloadRow, containers int) error {
	spec, active, err := activeSpec(ctx, q, row)
	if err != nil || !active {
		return err
	}
	allowance, err := billing.ReadAllowance(ctx, tx, uuid.UUID(workspace), billing.Replacing{
		App: row.AppName, Workloads: []billing.WorkloadKey{{Kind: row.Kind, Name: row.Name}},
	})
	if err != nil {
		return err
	}
	scaled := billing.DeclaredBy(&spec.Resources, spec.Placement, spec.Autoscaler)
	scaled.MinContainers = containers
	return allowance.ScaleRefusal(scaled.WarmFloors())
}

func activeSpec(ctx context.Context, q *Queries, row PodWorkloadRow) (spec apitypes.WorkloadSpec, active bool, err error) {
	if row.ActiveReleaseID == nil {
		return spec, false, nil
	}
	releases, err := q.ReleaseSpecs(ctx, []uuid.UUID{*row.ActiveReleaseID})
	if err != nil {
		return spec, false, fmt.Errorf("read release spec: %w", err)
	}
	if len(releases) == 0 {
		return spec, false, nil
	}
	return releases[0].Spec, true, nil
}

// AdmitPod returns billing's refusal to start a container of the pod's
// active release, leaving aside the account's concurrency limit, which a
// wake waits out.
func (e *Execution) AdmitPod(ctx context.Context, workspace identity.WorkspaceID, workload uuid.UUID) error {
	err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		q := e.queries.WithTx(tx)
		row, err := e.lockPod(ctx, q, workspace, workload)
		if err != nil {
			return err
		}
		spec, active, err := activeSpec(ctx, q, row)
		if err != nil || !active {
			return err
		}
		req := billing.DeclaredBy(&spec.Resources, spec.Placement, spec.Autoscaler).Request(uuid.UUID(workspace))
		req.Database = spec.Pod != nil && spec.Pod.Kind == apitypes.PodKindDatabase
		_, err = billing.Admit(ctx, tx, req)
		return err
	})
	if err != nil {
		return fmt.Errorf("admit pod: %w", err)
	}
	return nil
}

// WakePod asks for a container of an active pod now, as a connection or a
// devbox start does, and retries its release if it stopped starting. It
// returns the Failure RetryStarts holds the release on, or nil.
func (e *Execution) WakePod(ctx context.Context, workspace identity.WorkspaceID, workload uuid.UUID) (*Failure, error) {
	var held *Failure
	err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		q := e.queries.WithTx(tx)
		row, err := e.lockPod(ctx, q, workspace, workload)
		if err != nil {
			return err
		}
		if err := Refusal(row.AppName, row.Name, row.AppState, row.DesiredState); err != nil {
			return err
		}
		state, err := q.PodState(ctx, workload)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read pod state: %w", err)
		}
		if state.Replicas != nil && *state.Replicas == 0 {
			return &apitypes.Error{Code: apitypes.Conflict, Message: fmt.Sprintf(
				"%s is scaled to 0; scale it with `lazycloud workload scale %s --app %s --containers 1`", row.Name, row.Name, row.AppName)}
		}
		if err := q.WakePod(ctx, workload); err != nil {
			return fmt.Errorf("wake pod: %w", err)
		}
		if row.ActiveReleaseID == nil {
			return nil
		}
		release := *row.ActiveReleaseID
		retries, err := RetryStarts(ctx, tx, []uuid.UUID{release})
		if err != nil {
			return err
		}
		held = retries[release]
		return database.Notify(ctx, tx, database.ChannelExecution, release.String())
	})
	if err != nil {
		return nil, fmt.Errorf("wake pod: %w", err)
	}
	return held, nil
}

// ParkPod stops a pod's serve containers, starting ones included, and keeps
// them stopped until the next wake or scale, as a devbox stop does. Its disks
// are saved as they stop.
func (e *Execution) ParkPod(ctx context.Context, workspace identity.WorkspaceID, workload uuid.UUID) error {
	err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		q := e.queries.WithTx(tx)
		if _, err := e.lockPod(ctx, q, workspace, workload); err != nil {
			return err
		}
		if err := q.ParkPod(ctx, workload); err != nil {
			return fmt.Errorf("park pod: %w", err)
		}
		if _, err := q.StopPendingServeContainersOfWorkload(ctx, workload); err != nil {
			return fmt.Errorf("stop pending containers: %w", err)
		}
		rows, err := q.DrainServeContainersOfWorkload(ctx, workload)
		if err != nil {
			return fmt.Errorf("drain containers: %w", err)
		}
		drained := make([]drainedContainer, len(rows))
		for n, r := range rows {
			drained[n] = drainedContainer{id: r.ID, host: r.HostID}
		}
		return notifyHosts(ctx, tx, drained)
	})
	if err != nil {
		return fmt.Errorf("park pod: %w", err)
	}
	return nil
}

// PodReplicas returns the count a scale set, or nil when the pod follows
// its connections.
func (e *Execution) PodReplicas(ctx context.Context, workload uuid.UUID) (*int, error) {
	row, err := e.queries.PodState(ctx, workload)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read pod state: %w", err)
	}
	return database.IntOf(row.Replicas), nil
}
