package execution

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
)

// StartFailureLimit is how many consecutive failed starts stop background
// restarts of a release.
const StartFailureLimit = 3

const (
	podStartedAfter      = time.Minute
	databaseStartedAfter = 10 * time.Minute
)

func (r LockContainerRow) pod() bool { return r.WorkloadKind == string(apitypes.WorkloadKindPod) }

func (r LockContainerRow) started() bool {
	after := podStartedAfter
	if r.Database {
		after = databaseStartedAfter
	}
	return r.ReadyAt != nil && time.Since(*r.ReadyAt) >= after
}

func clearFailuresOfStarted(ctx context.Context, q *Queries, row LockContainerRow) error {
	if !row.pod() || !row.started() {
		return nil
	}
	if err := q.ResetStartFailures(ctx, *row.ReleaseID); err != nil {
		return fmt.Errorf("clear the start failures of a pod that ran: %w", err)
	}
	return nil
}

// ContainerExit describes why a container stopped.
type ContainerExit struct {
	Reason  StopReason
	Message string
	// LoadError is the handler import failure for StopLoadError.
	LoadError *Failure
	// ExitCode is how a pod's command exited, for StopExited.
	ExitCode *int
	// Preempted retries its running attempts as preempted, outside their
	// policy, as a lost host's are.
	Preempted bool
	// Final marks a failed start no retry can pass, so the release stops
	// starting at once.
	Final      bool
	Superseded bool
}

func (e *Execution) containerExited(ctx context.Context, tx pgx.Tx, container ContainerID, exit ContainerExit) error {
	row, stopped, err := e.lockContainerThenLoseAttempts(ctx, tx, container, exit)
	if err != nil || !stopped {
		return err
	}
	q := e.queries.WithTx(tx)
	if row.buildContainer() {
		return e.notifyStopped(ctx, tx, row.HostID, row.ReleaseID, row.ImageBuildID)
	}
	release := *row.ReleaseID
	if err := clearFailuresOfStarted(ctx, q, row); err != nil {
		return err
	}
	if err := notifyDatabase(ctx, tx, q, row.ID); err != nil {
		return err
	}

	reason := exit.Reason
	podLoadsNothing := row.pod() && reason == StopLoadError
	if podLoadsNothing || row.failedToStart(reason) {
		reason = StopStartFailed
	}
	if exit.Superseded && (reason == StopLoadError || reason == StopStartFailed) {
		return e.notifyStopped(ctx, tx, row.HostID, row.ReleaseID, row.ImageBuildID)
	}
	var failQueued *Failure
	switch reason {
	case StopLoadError:
		failQueued = exit.LoadError
		if failQueued == nil {
			failQueued = &Failure{Kind: FailureLoadError, Message: exit.Message}
		}
		if failQueued.Traceback != "" && row.HostID != nil {
			trace := ContainerLogLine{LogLine: LogLine{Stream: LogStderr, Data: failQueued.Traceback, Time: time.Now()}}
			if err := e.appendContainerLogs(ctx, tx, compute.HostID(*row.HostID), container, []ContainerLogLine{trace}); err != nil {
				return fmt.Errorf("record the load error's traceback: %w", err)
			}
		}
		first, err := q.RecordLoadError(ctx, RecordLoadErrorParams{ID: release, LoadError: &failQueued.Message})
		if err != nil {
			return fmt.Errorf("record load error: %w", err)
		}
		if first {
			if err := q.EnqueueWorkloadFailedWebhook(ctx, EnqueueWorkloadFailedWebhookParams{
				ReleaseID: release, Reason: string(StopLoadError), Message: failQueued.Message,
			}); err != nil {
				return fmt.Errorf("enqueue workload.failed webhooks: %w", err)
			}
		}
	case StopStartFailed:
		if neverPlaced := ContainerState(row.State) == ContainerPending; neverPlaced {
			placed, err := q.ReleaseHasPlacedContainer(ctx, ReleaseHasPlacedContainerParams{ReleaseID: release, ID: uuid.UUID(container)})
			if err != nil {
				return fmt.Errorf("read the release's placed containers: %w", err)
			}
			if !placed {
				failQueued = &Failure{Kind: FailureStartFailed, Message: exit.Message}
			}
			break
		}
		failures, err := q.CountStartFailure(ctx, CountStartFailureParams{ID: release, Final: exit.Final, StartFailureLimit: StartFailureLimit})
		if err != nil {
			return fmt.Errorf("count start failure: %w", err)
		}
		if failures >= StartFailureLimit {
			failQueued = &Failure{Kind: FailureStartFailed, Message: exit.Message}
		}
		if failures == StartFailureLimit {
			if err := q.EnqueueWorkloadFailedWebhook(ctx, EnqueueWorkloadFailedWebhookParams{
				ReleaseID: release, Reason: string(StopStartFailed), Message: exit.Message,
			}); err != nil {
				return fmt.Errorf("enqueue workload.failed webhooks: %w", err)
			}
		}
	case StopRequested, StopCrashed, StopOutOfMemory, StopHostLost, StopExited:
	}
	if failQueued != nil {
		queued, err := e.lockQueuedWithDependents(ctx, q, release, math.MaxInt32)
		if err != nil {
			return err
		}
		if err := e.failQueued(ctx, tx, queued, nil, *failQueued, cascadeDependents); err != nil {
			return err
		}
	}

	return e.notifyStopped(ctx, tx, row.HostID, row.ReleaseID, row.ImageBuildID)
}

func (e *Execution) lockContainerThenLoseAttempts(ctx context.Context, tx pgx.Tx, container ContainerID, exit ContainerExit) (LockContainerRow, bool, error) {
	q := e.queries.WithTx(tx)
	row, err := q.LockContainer(ctx, uuid.UUID(container))
	if err != nil {
		return row, false, fmt.Errorf("lock container: %w", err)
	}
	if ContainerState(row.State) == ContainerStopped {
		return row, false, nil
	}
	message := exit.Message
	if err := q.StopContainer(ctx, StopContainerParams{
		ID: row.ID, StopReason: new(string(exit.Reason)), ExitMessage: &message, ExitCode: int32Of(exit.ExitCode),
	}); err != nil {
		return row, false, fmt.Errorf("stop container: %w", err)
	}
	attempts, err := q.RunningAttemptsOnContainer(ctx, row.ID)
	if err != nil {
		return row, false, fmt.Errorf("list running attempts: %w", err)
	}
	lost := exit.attemptFailure()
	outcomes := make([]AttemptOutcome, len(attempts))
	for n, attempt := range attempts {
		outcomes[n] = AttemptOutcome{Attempt: AttemptID(attempt), State: AttemptLost, Failure: lost}
	}
	stale, err := e.finishAttempts(ctx, tx, outcomes)
	if err != nil {
		return row, false, err
	}
	if slices.Contains(stale, true) {
		return row, false, ErrStaleAttempt
	}
	return row, true, nil
}

func (exit ContainerExit) attemptFailure() *Failure {
	lost := &Failure{Kind: FailureLost, Message: fmt.Sprintf("container stopped: %s", exit.Reason)}
	if exit.Reason == StopHostLost || exit.Preempted {
		lost = &Failure{Kind: FailurePreempted, Message: "lost to preemption"}
	}
	if exit.Message != "" {
		lost.Message += ": " + exit.Message
	}
	return lost
}

func (r LockContainerRow) buildContainer() bool { return r.ReleaseID == nil }

func (r LockContainerRow) failedToStart(reason StopReason) bool {
	if reason != StopCrashed && reason != StopOutOfMemory && reason != StopExited {
		return false
	}
	switch ContainerState(r.State) {
	case ContainerStarting:
		return true
	case ContainerReady:
		return r.pod() && !r.Database && !r.started()
	case ContainerPending, ContainerDraining, ContainerStopped:
	}
	return false
}

func notifyDatabase(ctx context.Context, tx pgx.Tx, q *Queries, container uuid.UUID) error {
	root, err := q.ContainerDatabase(ctx, container)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the container's database: %w", err)
	}
	return database.Notify(ctx, tx, database.ChannelDatabase, root.String())
}

func (e *Execution) notifyStopped(ctx context.Context, tx pgx.Tx, host, release, build *uuid.UUID) error {
	if host != nil {
		if err := database.Notify(ctx, tx, database.ChannelHost, host.String()); err != nil {
			return err
		}
	}
	return wakeStarter(ctx, tx, release, build)
}

func wakeStarter(ctx context.Context, tx pgx.Tx, release, build *uuid.UUID) error {
	switch {
	case release != nil:
		return database.Notify(ctx, tx, database.ChannelExecution, release.String())
	case build != nil:
		return database.Notify(ctx, tx, database.ChannelImageBuild, build.String())
	}
	return database.Notify(ctx, tx, database.ChannelExecution, "")
}

func int32Of(v *int) *int32 {
	if v == nil {
		return nil
	}
	return new(arith.ClampInt32(*v))
}
