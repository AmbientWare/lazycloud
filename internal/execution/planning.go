package execution

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/pick"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

const (
	planningBatch    = 100
	cancelBatch      = 1000
	startBackoffBase = 5 * time.Second
	startBackoffMax  = time.Minute
)

// PlanResult summarizes one planning pass.
type PlanResult struct {
	// Skipped means another planner held the planning lock.
	Skipped bool
	// Created counts new pending containers; placement should run.
	Created int
	// RetryAt is the earliest time a release held back after failed starts
	// may start a container; zero when none is held.
	RetryAt time.Time
}

type releasePlan struct {
	release   uuid.UUID
	created   []uuid.UUID
	stopped   []uuid.UUID
	drained   []drainedContainer
	cancelled int
	retryAt   time.Time
}

type drainedContainer struct {
	id   uuid.UUID
	host *uuid.UUID
}

func (r *PlanResult) add(p releasePlan) {
	r.Created += len(p.created)
	r.RetryAt = pick.EarlierSet(r.RetryAt, p.retryAt)
}

func (p *releasePlan) holdStart(shape ReleaseShape) bool {
	if shape.StartFailures <= 0 || shape.LastStoppedAt == nil {
		return false
	}
	at := shape.LastStoppedAt.Add(startBackoff(shape.StartFailures))
	if !time.Now().Before(at) {
		return false
	}
	p.retryAt = at
	return true
}

func startBackoff(failures int32) time.Duration {
	return arith.Doubled(startBackoffBase, startBackoffMax, int(failures)-1)
}

func (s ReleaseShape) create(workspace uuid.UUID, slots int32) CreatePendingContainersParams {
	return CreatePendingContainersParams{
		WorkspaceID: workspace, ReleaseID: s.ID, Slots: slots, CpuMillis: s.CpuMillis,
		MemoryBytes: s.MemoryBytes + mountReserve(s.Mounters), GpuCount: s.GpuCount,
		RateClass: string(billing.RateClassFor(s.Pinned, s.Preemptible)), AllowList: []string{},
	}
}

const planningLock = "execution-planning"

func planReleases[R any](ctx context.Context, e *Execution, logger *slog.Logger,
	list func(context.Context, *Queries, uuid.UUID) ([]R, error), shape func(R) ReleaseShape,
	decide func(context.Context, pgx.Tx, R, *releasePlan) error,
) (PlanResult, error) {
	var result PlanResult
	after := uuid.Nil
	for {
		var plans []releasePlan
		var rows []R
		skipped := false
		err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
			plans, skipped = nil, false
			q := e.queries.WithTx(tx)
			locked, err := q.TryPlanningLock(ctx, planningLock)
			if err != nil {
				return fmt.Errorf("try planning lock: %w", err)
			}
			if !locked {
				skipped = true
				return nil
			}
			if rows, err = list(ctx, q, after); err != nil {
				return fmt.Errorf("list releases: %w", err)
			}
			for _, row := range rows {
				plan, decided, err := decideInSavepoint(ctx, tx, logger, shape(row).ID, func(savepoint pgx.Tx, plan *releasePlan) error {
					return decide(ctx, savepoint, row, plan)
				})
				if err != nil {
					return err
				}
				if decided {
					plans = append(plans, plan)
				}
			}
			return nil
		})
		if err != nil {
			return result, fmt.Errorf("planning batch: %w", err)
		}
		if skipped {
			result.Skipped = true
			return result, nil
		}
		for _, plan := range plans {
			result.add(plan)
			logPlan(ctx, logger, plan)
		}
		if len(rows) < planningBatch {
			return result, nil
		}
		after = shape(rows[len(rows)-1]).ID
	}
}

func decideInSavepoint(ctx context.Context, tx pgx.Tx, logger *slog.Logger, release uuid.UUID,
	decide func(pgx.Tx, *releasePlan) error,
) (releasePlan, bool, error) {
	plan := releasePlan{release: release}
	err := pgx.BeginFunc(ctx, tx, func(savepoint pgx.Tx) error { return decide(savepoint, &plan) })
	if err == nil {
		return plan, true, nil
	}
	if ctx.Err() != nil {
		return plan, false, fmt.Errorf("plan release %s: %w", release, ctx.Err())
	}
	logger.ErrorContext(ctx, "plan release", "release_id", release, "error", err)
	return plan, false, nil
}

// Plan decides how many containers each function release with demand or
// live containers needs, creates pending containers for placement and
// drains the ones no longer needed. max_containers counts every live
// container, draining ones included. A release that is active again takes
// back the drain its stop caused from each container that still runs a task.
func (e *Execution) Plan(ctx context.Context, logger *slog.Logger) (PlanResult, error) {
	return planReleases(ctx, e, logger,
		func(ctx context.Context, q *Queries, after uuid.UUID) ([]PlanningReleasesRow, error) {
			return q.PlanningReleases(ctx, PlanningReleasesParams{AfterID: after, BatchSize: planningBatch})
		},
		func(r PlanningReleasesRow) ReleaseShape { return r.ReleaseShape }, e.planRelease)
}

func (e *Execution) planRelease(ctx context.Context, tx pgx.Tx, release PlanningReleasesRow, plan *releasePlan) error {
	if release.Stopping {
		return e.stopRelease(ctx, tx, release.Retiring, plan)
	}
	shape := release.ReleaseShape
	if shape.CpuMillis <= 0 || shape.MemoryBytes <= 0 {
		return errors.New("release spec has no resources")
	}
	if release.Active && release.Draining > 0 {
		resumed, err := e.queries.WithTx(tx).ResumeDrainedContainers(ctx, ResumeDrainedContainersParams{
			ReleaseID: plan.release, ExitMessage: new(drainedWithWorkload),
		})
		if err != nil {
			return fmt.Errorf("resume drained containers: %w", err)
		}
		if n := arith.ClampInt32(len(resumed)); n > 0 {
			release.Ready, release.Draining = release.Ready+n, release.Draining-n
			if err := database.Notify(ctx, tx, database.ChannelClaim, plan.release.String()); err != nil {
				return err
			}
		}
	}
	leave, err := e.leaving(ctx, tx, plan, release.Leaving)
	if err != nil {
		return err
	}
	minimum := 0
	if release.keepsWarmMinimum() {
		minimum = int(release.MinContainers)
	}
	desired := desiredContainers(
		int(release.QueuedAvailable)+int(release.Running)-leave.attemptsOnDrained,
		int(release.TasksPerContainer), minimum, int(release.MaxContainers),
	)
	active, live := leave.counts(release.Pending, release.Starting, release.Ready, release.Draining)

	pairs, grow := leave.starts(active, desired, int(release.MaxContainers)-live)
	if pairs+grow > 0 {
		return e.start(ctx, tx, plan, shape, shape.create(release.WorkspaceID, release.Slots),
			leave.unpaired[:pairs], pairs+grow, scaleUpFor(live == 0 && release.QueuedAvailable+release.Running == 0))
	}
	return e.trim(ctx, tx, plan, active-desired, release.Pending, func(count int) error {
		if release.Ready == 0 {
			return nil
		}
		return e.drainIdle(ctx, tx, plan, release.KeepWarmSeconds, count)
	})
}

func (r PlanningReleasesRow) keepsWarmMinimum() bool {
	return r.Active && !r.LoadFailed && r.ReleaseShape.StartFailures < StartFailureLimit
}

func (e *Execution) trim(ctx context.Context, tx pgx.Tx, plan *releasePlan, excess int, pending int32, drain func(count int) error) error {
	if n := min(excess, int(pending)); n > 0 {
		stopped, err := e.queries.WithTx(tx).StopNewestPendingContainers(ctx, StopNewestPendingContainersParams{
			ReleaseID: plan.release, Count: arith.ClampInt32(n),
		})
		if err != nil {
			return fmt.Errorf("stop pending containers: %w", err)
		}
		plan.stopped = stopped
		excess -= len(stopped)
	}
	if excess <= 0 {
		return nil
	}
	return drain(excess)
}

func (e *Execution) drainExcess(ctx context.Context, tx pgx.Tx, plan *releasePlan) func(count int) error {
	return func(count int) error {
		rows, err := e.queries.WithTx(tx).DrainExcessContainers(ctx, DrainExcessContainersParams{
			ReleaseID: plan.release, Count: arith.ClampInt32(count),
		})
		if err != nil {
			return fmt.Errorf("drain containers: %w", err)
		}
		return plan.record(ctx, tx, len(rows), func(n int) drainedContainer { return drainedContainer{rows[n].ID, rows[n].HostID} })
	}
}

type leaving struct {
	drainedNow           int
	attemptsOnDrained    int
	replacementsStarting int
	unpaired             []uuid.UUID
}

func (e *Execution) leaving(ctx context.Context, tx pgx.Tx, plan *releasePlan, may bool) (leaving, error) {
	var l leaving
	if !may {
		return l, nil
	}
	rows, err := e.queries.WithTx(tx).LeavingContainers(ctx, plan.release)
	if err != nil {
		return l, fmt.Errorf("read leaving containers: %w", err)
	}
	var drain []uuid.UUID
	for _, r := range rows {
		switch {
		case r.ReplacementReady || r.Running > 0:
			drain = append(drain, r.ID)
			l.attemptsOnDrained += int(r.Running)
		case r.Replaced:
			l.replacementsStarting++
		default:
			l.unpaired = append(l.unpaired, r.ID)
		}
	}
	l.drainedNow = len(drain)
	return l, e.drainLeaving(ctx, tx, plan, drain)
}

func (l leaving) counts(pending, starting, ready, draining int32) (active, live int) {
	n := int(pending + starting + ready)
	return n - l.drainedNow - l.replacementsStarting, n + int(draining) - l.replacementsStarting
}

func (l leaving) starts(active, desired, room int) (pairs, grow int) {
	pairs = min(len(l.unpaired), max(desired-active+len(l.unpaired), 0))
	return pairs, max(min(desired-active, room), 0)
}

func (e *Execution) start(ctx context.Context, tx pgx.Tx, plan *releasePlan, shape ReleaseShape,
	create CreatePendingContainersParams, replaces []uuid.UUID, count int, cause scaleUpCause,
) error {
	if plan.holdStart(shape) {
		return nil
	}
	grant, err := billing.Admit(ctx, tx, billing.Request{
		Workspace: create.WorkspaceID, Start: count, GPUs: int(shape.GpuCount),
		GPUModels: billingModels(shape.GpuModels), Pinned: shape.Pinned, Machine: shape.Machine,
	})
	if refusedToWait(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("admit containers: %w", err)
	}
	if paired := min(grant.Start, len(replaces)); paired < len(replaces) {
		if err := e.drainLeaving(ctx, tx, plan, replaces[paired:]); err != nil {
			return err
		}
		replaces = replaces[:paired]
	}
	if grant.Start == 0 {
		return nil
	}
	q := e.queries.WithTx(tx)
	ctx, span, err := e.scaleUp(ctx, q, shape.ID, grant.Start, cause)
	if err != nil {
		return err
	}
	defer span.End()
	create.Count, create.Replaces, create.Traceparent = arith.ClampInt32(grant.Start), replaces, telemetry.StoredTraceParent(ctx)
	created, err := q.CreatePendingContainers(ctx, create)
	if err != nil {
		return fmt.Errorf("create containers: %w", err)
	}
	plan.created = created
	return nil
}

func (e *Execution) drainLeaving(ctx context.Context, tx pgx.Tx, plan *releasePlan, ids []uuid.UUID) error {
	if len(ids) == 0 {
		return nil
	}
	rows, err := e.queries.WithTx(tx).DrainLeavingContainers(ctx, ids)
	if err != nil {
		return fmt.Errorf("drain leaving containers: %w", err)
	}
	return plan.record(ctx, tx, len(rows), func(n int) drainedContainer { return drainedContainer{rows[n].ID, rows[n].HostID} })
}

func (p *releasePlan) record(ctx context.Context, tx pgx.Tx, n int, row func(int) drainedContainer) error {
	drained := make([]drainedContainer, n)
	for i := range drained {
		drained[i] = row(i)
	}
	p.drained = append(p.drained, drained...)
	return notifyHosts(ctx, tx, drained)
}

func refusedToWait(err error) bool {
	code := apitypes.CodeOf(err)
	return code == apitypes.PaymentRequired || code == apitypes.Unsupported
}

func desiredContainers(demand, tasksPerContainer, minimum, maximum int) int {
	needed := arith.CeilDiv(demand, max(tasksPerContainer, 1))
	return max(min(max(needed, minimum), maximum), 0)
}

// drainIdle moves up to count idle ready containers to draining. Locking and
// draining are separate statements: the drain's snapshot is taken after the
// locks, so it sees any attempt a claim committed before them, and SKIP
// LOCKED passes over containers a claim holds FOR SHARE.
func (e *Execution) drainIdle(ctx context.Context, tx pgx.Tx, plan *releasePlan, keepWarmSeconds int32, count int) error {
	q := e.queries.WithTx(tx)
	keepWarm := float64(keepWarmSeconds)
	locked, err := q.LockIdleContainers(ctx, LockIdleContainersParams{
		ReleaseID: plan.release, KeepWarmSeconds: keepWarm, Count: arith.ClampInt32(count),
	})
	if err != nil {
		return fmt.Errorf("lock idle containers: %w", err)
	}
	if len(locked) == 0 {
		return nil
	}
	rows, err := q.DrainIdleContainers(ctx, DrainIdleContainersParams{Ids: locked, KeepWarmSeconds: keepWarm})
	if err != nil {
		return fmt.Errorf("drain idle containers: %w", err)
	}
	return plan.record(ctx, tx, len(rows), func(n int) drainedContainer { return drainedContainer{rows[n].ID, rows[n].HostID} })
}

// drainedWithWorkload is the cause a container records when its release
// stops with its workload or app.
const drainedWithWorkload = "workload stopped"

func (e *Execution) stopRelease(ctx context.Context, tx pgx.Tx, retiring bool, plan *releasePlan) error {
	q := e.queries.WithTx(tx)
	release := plan.release
	stopped, err := q.StopAllPendingContainers(ctx, StopAllPendingContainersParams{ReleaseID: release, ExitMessage: new(drainedWithWorkload)})
	if err != nil {
		return fmt.Errorf("stop pending containers: %w", err)
	}
	plan.stopped = stopped
	drained, err := q.DrainAllContainers(ctx, DrainAllContainersParams{ReleaseID: release, ExitMessage: new(drainedWithWorkload)})
	if err != nil {
		return fmt.Errorf("drain containers: %w", err)
	}
	if err := plan.record(ctx, tx, len(drained), func(n int) drainedContainer { return drainedContainer{drained[n].ID, drained[n].HostID} }); err != nil {
		return err
	}
	queued, err := e.lockQueuedWithDependents(ctx, q, release, cancelBatch)
	if err != nil {
		return err
	}
	cancelled, err := q.CancelQueuedTasks(ctx, queued)
	if err != nil {
		return fmt.Errorf("cancel queued tasks: %w", err)
	}
	plan.cancelled = len(cancelled)
	if err := e.finishTasks(ctx, tx, CallbackCancelled, cancelled, cascadeDependents); err != nil {
		return err
	}
	if !retiring {
		return nil
	}
	running, err := q.CancelRunningTasksOfRelease(ctx, CancelRunningTasksOfReleaseParams{ReleaseID: release, BatchSize: cancelBatch})
	if err != nil {
		return fmt.Errorf("cancel running tasks: %w", err)
	}
	if len(running) == 0 {
		return nil
	}
	plan.cancelled += len(running)
	ids := make([]uuid.UUID, len(running))
	attempts := make([]uuid.UUID, 0, len(running))
	hosts := make([]string, 0, len(running))
	for n, task := range running {
		ids[n] = task.ID
		if task.CurrentAttemptID != nil {
			attempts = append(attempts, *task.CurrentAttemptID)
		}
		if task.HostID != nil {
			hosts = append(hosts, task.HostID.String())
		}
	}
	if err := e.cancelAttemptsThenDependents(ctx, tx, attempts, ids); err != nil {
		return err
	}
	if err := database.NotifyAll(ctx, tx, database.ChannelHost, hosts); err != nil {
		return err
	}
	return database.Notify(ctx, tx, database.ChannelExecution, release.String())
}

func notifyHosts(ctx context.Context, tx pgx.Tx, drained []drainedContainer) error {
	hosts := make([]string, 0, len(drained))
	for _, container := range drained {
		if container.host != nil {
			hosts = append(hosts, container.host.String())
		}
	}
	return database.NotifyAll(ctx, tx, database.ChannelHost, hosts)
}

func logPlan(ctx context.Context, logger *slog.Logger, plan releasePlan) {
	release := plan.release
	for _, id := range plan.created {
		logger.InfoContext(ctx, "container requested", "release_id", release, "container_id", id)
	}
	for _, id := range plan.stopped {
		logger.InfoContext(ctx, "pending container stopped", "release_id", release, "container_id", id)
	}
	for _, container := range plan.drained {
		logger.InfoContext(ctx, "container draining", "release_id", release, "container_id", container.id, "host_id", container.host)
	}
	if plan.cancelled > 0 {
		logger.InfoContext(ctx, "queued tasks cancelled", "release_id", release, "count", plan.cancelled)
	}
}

// HasLiveWork reports whether a queued or running task or a live container
// exists.
func (e *Execution) HasLiveWork(ctx context.Context) (bool, error) {
	live, err := e.queries.HasLiveWork(ctx)
	if err != nil {
		return false, fmt.Errorf("probe live work: %w", err)
	}
	return live, nil
}
