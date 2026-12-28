package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
)

// ErrStaleAttempt means the attempt is no longer running on the caller's
// container, so its outcome is discarded.
var ErrStaleAttempt = errors.New("attempt is no longer running")

// AttemptOutcome is how an attempt ended.
type AttemptOutcome struct {
	Attempt AttemptID
	// State is any state except AttemptRunning.
	State AttemptState
	// Result is set when State is AttemptSucceeded.
	Result json.RawMessage
	// Failure is set when State is AttemptFailed, AttemptTimedOut or
	// AttemptLost.
	Failure *Failure
	// PlatformStopped requeues the task without charging it an attempt or a
	// preemption.
	PlatformStopped bool
}

func (o AttemptOutcome) validate() error {
	switch o.State {
	case AttemptSucceeded:
		if o.Result == nil {
			return errors.New("succeeded attempt without a result")
		}
	case AttemptFailed, AttemptTimedOut, AttemptLost:
		if o.Failure == nil {
			return fmt.Errorf("%s attempt without a failure", o.State)
		}
	case AttemptCancelled, AttemptUnstarted:
	case AttemptRunning:
		return errors.New("an outcome cannot be running")
	}
	return nil
}

type attemptEnd struct {
	outcome   AttemptOutcome
	container *ContainerID
}

func (e *Execution) finishAttempts(ctx context.Context, tx pgx.Tx, outcomes []AttemptOutcome) ([]bool, error) {
	ends := make([]attemptEnd, len(outcomes))
	for n, o := range outcomes {
		ends[n] = attemptEnd{outcome: o}
	}
	return e.finishAttemptEnds(ctx, tx, nil, ends)
}

func (e *Execution) finishCompletions(ctx context.Context, tx pgx.Tx, host compute.HostID, completions []Completion) ([]bool, error) {
	ends := make([]attemptEnd, len(completions))
	for n, c := range completions {
		ends[n] = attemptEnd{outcome: c.Outcome, container: &c.Container}
	}
	return e.finishAttemptEnds(ctx, tx, &host, ends)
}

func (e *Execution) finishAttemptEnds(ctx context.Context, tx pgx.Tx, host *compute.HostID, ends []attemptEnd) ([]bool, error) {
	stale := make([]bool, len(ends))
	if len(ends) == 0 {
		return stale, nil
	}
	ids := make([]uuid.UUID, 0, len(ends))
	seen := make(map[uuid.UUID]bool, len(ends))
	for n, end := range ends {
		o := end.outcome
		if err := o.validate(); err != nil {
			return nil, err
		}
		id := uuid.UUID(o.Attempt)
		if seen[id] {
			stale[n] = true
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	q := e.queries.WithTx(tx)
	taskRows, err := q.LockTasksForAttempts(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("lock tasks: %w", err)
	}
	tasks := make(map[uuid.UUID]LockTasksForAttemptsRow, len(taskRows))
	for _, row := range taskRows {
		tasks[row.AttemptID] = row
	}
	attemptRows, err := q.LockRunningAttempts(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("lock attempts: %w", err)
	}
	running := make(map[uuid.UUID]LockRunningAttemptsRow, len(attemptRows))
	for _, row := range attemptRows {
		running[row.ID] = row
	}

	var set SetAttemptStatesParams
	var live []liveOutcome
	var unstarted []uuid.UUID
	wakeHost := false
	for n, end := range ends {
		if stale[n] {
			continue
		}
		o := end.outcome
		id := uuid.UUID(o.Attempt)
		task, locked := tasks[id]
		attempt, ok := running[id]
		if !locked || !ok ||
			(host != nil && (attempt.HostID == nil || *attempt.HostID != uuid.UUID(*host))) ||
			(end.container != nil && attempt.ContainerID != uuid.UUID(*end.container)) {
			stale[n] = true
			continue
		}
		if o.State == AttemptUnstarted {
			unstarted = append(unstarted, id)
		} else {
			set.Ids = append(set.Ids, id)
			set.States = append(set.States, string(o.State))
			set.Preempted = append(set.Preempted, o.Failure != nil && o.Failure.Kind == FailurePreempted)
		}
		wakeHost = wakeHost || (host != nil && ContainerState(attempt.ContainerState) == ContainerDraining)
		if TaskStatus(task.Status) == TaskRunning && task.CurrentAttemptID != nil && *task.CurrentAttemptID == id &&
			o.State != AttemptCancelled {
			live = append(live, liveOutcome{task: task, outcome: o})
		}
	}
	if len(set.Ids) > 0 {
		if err := q.SetAttemptStates(ctx, set); err != nil {
			return nil, fmt.Errorf("set attempt states: %w", err)
		}
	}
	if err := e.advanceTasks(ctx, tx, live); err != nil {
		return nil, err
	}
	if len(unstarted) > 0 {
		if err := q.DeleteAttempts(ctx, unstarted); err != nil {
			return nil, fmt.Errorf("delete unstarted attempts: %w", err)
		}
	}
	if wakeHost {
		if err := database.Notify(ctx, tx, database.ChannelHost, host.String()); err != nil {
			return nil, err
		}
	}
	return stale, nil
}

type liveOutcome struct {
	task    LockTasksForAttemptsRow
	outcome AttemptOutcome
}

func (e *Execution) advanceTasks(ctx context.Context, tx pgx.Tx, live []liveOutcome) error {
	if len(live) == 0 {
		return nil
	}
	q := e.queries.WithTx(tx)
	policies, err := e.retryPolicies(ctx, q, live)
	if err != nil {
		return err
	}
	var results InsertTaskResultsParams
	var requeue RequeueTasksParams
	var retryFailures []Failure
	var failed FailRunningTasksParams
	var claimable, ids, releases []string
	var unclaim []uuid.UUID
	for _, l := range live {
		task, o := l.task, l.outcome
		ids = append(ids, task.ID.String())
		releases = append(releases, task.ReleaseID.String())
		if o.State == AttemptSucceeded {
			results.TaskIds = append(results.TaskIds, task.ID)
			results.Data = append(results.Data, o.Result)
			continue
		}
		if o.State == AttemptUnstarted {
			unclaim = append(unclaim, task.ID)
			claimable = append(claimable, task.ReleaseID.String())
			continue
		}
		failure := *o.Failure
		preempted := failure.Kind == FailurePreempted
		policy := policies[task.ReleaseID]
		switch {
		case o.PlatformStopped || preempted && task.Preemptions+1 < MaxPreemptions:
			requeue.DelaySeconds = append(requeue.DelaySeconds, 0)
		case !failure.Final && policy.Retries(failure.Kind, int(task.AttemptCount), int(task.MaxAttempts)):
			requeue.DelaySeconds = append(requeue.DelaySeconds, policy.NextAttemptDelay(int(task.AttemptCount)+1).Seconds())
		default:
			if preempted {
				failure = Failure{Kind: FailurePreempted, Message: fmt.Sprintf(
					"Lost to preemption %d times. Turn preemptible off to run without preemption.", MaxPreemptions)}
			}
			encoded, err := json.Marshal(failure)
			if err != nil {
				return fmt.Errorf("encode failure: %w", err)
			}
			failed.Ids = append(failed.Ids, task.ID)
			failed.Failures = append(failed.Failures, encoded)
			failed.Preempted = append(failed.Preempted, preempted)
			continue
		}
		requeue.Ids = append(requeue.Ids, task.ID)
		requeue.Uncharged = append(requeue.Uncharged, preempted)
		requeue.Preempted = append(requeue.Preempted, preempted && !o.PlatformStopped)
		retryFailures = append(retryFailures, failure)
		claimable = append(claimable, task.ReleaseID.String())
	}
	if len(results.TaskIds) > 0 {
		if err := q.InsertTaskResults(ctx, results); err != nil {
			return fmt.Errorf("insert results: %w", err)
		}
		if err := q.SucceedTasks(ctx, results.TaskIds); err != nil {
			return fmt.Errorf("succeed tasks: %w", err)
		}
		if err := recordCallbacks(ctx, tx, CallbackSucceeded, results.TaskIds, nil); err != nil {
			return err
		}
	}
	if len(requeue.Ids) > 0 {
		if err := q.RequeueTasks(ctx, requeue); err != nil {
			return fmt.Errorf("requeue tasks: %w", err)
		}
		if err := recordCallbacks(ctx, tx, CallbackRetry, requeue.Ids, retryFailures); err != nil {
			return err
		}
	}
	if len(unclaim) > 0 {
		if err := q.UnclaimTasks(ctx, unclaim); err != nil {
			return fmt.Errorf("unclaim tasks: %w", err)
		}
	}
	if err := database.NotifyAll(ctx, tx, database.ChannelClaim, claimable); err != nil {
		return err
	}
	if len(failed.Ids) > 0 {
		if err := q.FailRunningTasks(ctx, failed); err != nil {
			return fmt.Errorf("fail tasks: %w", err)
		}
		if err := recordCallbacks(ctx, tx, CallbackFailed, failed.Ids, nil); err != nil {
			return err
		}
	}
	if err := e.resolveOutcomeDependents(ctx, tx, results.TaskIds, failed.Ids); err != nil {
		return err
	}
	if err := database.NotifyAll(ctx, tx, database.ChannelTask, ids); err != nil {
		return err
	}
	if err := notifyFinished(ctx, tx, slices.Concat(results.TaskIds, failed.Ids)); err != nil {
		return err
	}
	return database.NotifyAll(ctx, tx, database.ChannelExecution, releases)
}

func (e *Execution) retryPolicies(ctx context.Context, q *Queries, live []liveOutcome) (map[uuid.UUID]RetryPolicy, error) {
	var releases []uuid.UUID
	for _, l := range live {
		if l.outcome.Failure != nil && l.outcome.Failure.Kind.Retryable() {
			releases = append(releases, l.task.ReleaseID)
		}
	}
	if len(releases) == 0 {
		return nil, nil
	}
	rows, err := q.ReleaseSpecs(ctx, releases)
	if err != nil {
		return nil, fmt.Errorf("read release specs: %w", err)
	}
	policies := make(map[uuid.UUID]RetryPolicy, len(rows))
	for _, row := range rows {
		policies[row.ID] = RetryPolicyOf(row.Spec)
	}
	return policies, nil
}

func (e *Execution) resolveOutcomeDependents(ctx context.Context, tx pgx.Tx, succeeded, failed []uuid.UUID) error {
	if len(failed) == 0 {
		return e.resolveDependents(ctx, tx, succeeded, upstreamSucceeded)
	}
	if len(succeeded) == 0 && len(failed) == 1 {
		return e.resolveDependents(ctx, tx, failed, upstreamUnsuccessful)
	}
	locked, err := e.queries.WithTx(tx).LockOutcomeDependentsInIDOrder(ctx, LockOutcomeDependentsInIDOrderParams{Succeeded: succeeded, Failed: failed})
	if err != nil {
		return fmt.Errorf("lock dependents: %w", err)
	}
	if len(locked) == 0 {
		return nil
	}
	if err := e.resolveDependents(ctx, tx, succeeded, upstreamSucceeded); err != nil {
		return err
	}
	if !slices.ContainsFunc(locked, func(row LockOutcomeDependentsInIDOrderRow) bool { return row.AfterFailure }) {
		return nil
	}
	for _, id := range failed {
		if err := e.resolveDependents(ctx, tx, []uuid.UUID{id}, upstreamUnsuccessful); err != nil {
			return err
		}
	}
	return nil
}
