package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/pick"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

// MaxClaimInputBytes caps the total input bytes one claim returns, so a claim
// response stays well within the host message limit. A claim always returns
// its first due task, and one input is at most MaxPayloadBytes.
const MaxClaimInputBytes = 64 << 20

// ErrNotAssigned means the container is unknown or assigned to another host.
var ErrNotAssigned = errors.New("container is not assigned to this host")

// ClaimedTask is a task a container's slot runs as attempt Attempt.
type ClaimedTask struct {
	Task         TaskID
	Attempt      AttemptID
	Number       int
	MaxAttempts  int
	RetryOnError bool
	Input        json.RawMessage
	Deadline     time.Time
	// Root is the root of the task's call graph, the task itself when no
	// task spawned it; Parent is set when one did.
	Root   TaskID
	Parent *TaskID
	// Dependencies are the results of the upstream tasks the input refers
	// to.
	Dependencies []DependencyResult
	// TraceParent is the trace of the request that submitted the task;
	// empty when it was not traced.
	TraceParent string
}

func traceClaim(ctx context.Context, task ClaimedTask, due time.Time, container ContainerID, containerTrace string) {
	if !telemetry.SpanContextOf(task.TraceParent).IsValid() {
		return
	}
	_, span := telemetry.StartFor(ctx, task.TraceParent, "execution.queued", trace.WithTimestamp(due),
		trace.WithLinks(trace.Link{SpanContext: telemetry.SpanContextOf(containerTrace)}), trace.WithAttributes(telemetry.Task(task.Task.String()),
			attribute.String("lazycloud."+telemetry.KeyAttempt, task.Attempt.String()), telemetry.Container(container.String()),
			attribute.Int("lazycloud.attempt_number", task.Number)))
	span.End()
}

// DependencyResult is an upstream task's result.
type DependencyResult struct {
	Task   TaskID
	Result json.RawMessage
}

// ClaimTasks starts up to max attempts on container, bounded by its free
// slots and MaxClaimInputBytes, waiting up to wait for due queued tasks of its release. A container
// that is not ready claims nothing.
func (e *Execution) ClaimTasks(ctx context.Context, listener *database.Listener, host compute.HostID, container ContainerID, maxTasks int, wait time.Duration) ([]ClaimedTask, error) {
	release, err := e.queries.AssignedContainerRelease(ctx, AssignedContainerReleaseParams{
		ID: uuid.UUID(container), HostID: host.Ref(),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotAssigned
	}
	if err != nil {
		return nil, fmt.Errorf("read container: %w", err)
	}
	claimed, _, err := rereadOnWake(ctx, listener, database.ChannelClaim, []string{release.String()}, deadlineIn(wait),
		func() (reading[[]ClaimedTask], error) {
			claimed, next, err := e.claimOnce(ctx, host, container, maxTasks)
			return reading[[]ClaimedTask]{result: claimed, done: len(claimed) > 0, recheckAt: next}, err
		})
	return claimed, err
}

func (c LockContainerForClaimRow) runsTasks() bool {
	return ContainerState(c.State) == ContainerReady && ContainerPurpose(c.Purpose) == PurposeServe
}

func (e *Execution) claimOnce(ctx context.Context, host compute.HostID, container ContainerID, maxTasks int) ([]ClaimedTask, *time.Time, error) {
	var claimed []ClaimedTask
	var next *time.Time
	err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		q := e.queries.WithTx(tx)
		c, err := q.LockContainerForClaim(ctx, uuid.UUID(container))
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotAssigned
		}
		if err != nil {
			return fmt.Errorf("lock container: %w", err)
		}
		if c.HostID == nil || *c.HostID != uuid.UUID(host) {
			return ErrNotAssigned
		}
		if !c.runsTasks() {
			return nil
		}
		running, err := q.CountRunningAttemptsOnContainer(ctx, uuid.UUID(container))
		if err != nil {
			return fmt.Errorf("count running attempts: %w", err)
		}
		limit := min(maxTasks, int(c.Slots)-int(running))
		if limit <= 0 {
			return nil
		}
		spec := c.Spec
		timeout := 3600
		if spec.TimeoutSeconds != nil {
			timeout = *spec.TimeoutSeconds
		}
		rows, err := q.ClaimQueuedTasks(ctx, ClaimQueuedTasksParams{
			ReleaseID:      c.ReleaseID,
			MaxTasks:       arith.ClampInt32(limit),
			MaxInputBytes:  MaxClaimInputBytes,
			ContainerID:    uuid.UUID(container),
			TimeoutSeconds: float64(timeout),
		})
		if err != nil {
			return fmt.Errorf("claim tasks: %w", err)
		}
		if len(rows) == 0 {
			at, err := q.NextQueuedAt(ctx, c.ReleaseID)
			if err == nil {
				next = &at
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("read next queued task: %w", err)
			}
			return nil
		}
		policy := RetryPolicyOf(spec)
		claimed = make([]ClaimedTask, len(rows))
		ids := make([]uuid.UUID, len(rows))
		index := make(map[uuid.UUID]int, len(rows))
		for n, row := range rows {
			claimed[n] = ClaimedTask{
				Task: TaskID(row.TaskID), Attempt: AttemptID(row.AttemptID), Number: int(row.Number),
				MaxAttempts: int(row.MaxAttempts), RetryOnError: policy.Retries(FailureUserError, int(row.Number), int(row.MaxAttempts)),
				Input: row.Data, Deadline: row.DeadlineAt,
				Root: TaskID(row.RootTaskID), Parent: (*TaskID)(row.ParentTaskID),
			}
			claimed[n].TraceParent = pick.Value(row.Traceparent)
			traceClaim(ctx, claimed[n], row.AvailableAt, container, pick.Value(c.Traceparent))
			ids[n] = row.TaskID
			index[row.TaskID] = n
		}
		deps, err := q.DependencyResults(ctx, ids)
		if err != nil {
			return fmt.Errorf("read dependency results: %w", err)
		}
		for _, dep := range deps {
			task := &claimed[index[dep.TaskID]]
			task.Dependencies = append(task.Dependencies, DependencyResult{
				Task: TaskID(dep.DependsOn), Result: dep.Data,
			})
		}
		return nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("claim on container %s: %w", container, err)
	}
	return claimed, next, nil
}
