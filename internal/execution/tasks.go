package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

var (
	// ErrTaskNotFinished means the task is still queued or running.
	ErrTaskNotFinished error = &apitypes.Error{Code: apitypes.TaskNotFinished, Message: "the task has not finished"}
	// ErrNoResult means the task finished without a result: it failed or
	// was cancelled.
	ErrNoResult error = &apitypes.Error{Code: apitypes.NotFound, Message: "the task finished without a result"}
	// ErrInvalidFilter means a listing filter combination is unsupported.
	ErrInvalidFilter = errors.New("invalid filter")
)

// Task is a task as callers see it.
type Task struct {
	ID       TaskID
	App      string
	Function string
	Release  uuid.UUID
	// Version is the release's deployed version, nil for a working-tree
	// release.
	Version     *int
	Status      TaskStatus
	Attempts    int
	MaxAttempts int
	// Preemptions counts the attempts lost to preemption.
	Preemptions int
	// Parent is the task that spawned this one; Root is the root of its
	// call graph, the task itself when nothing spawned it.
	Parent *TaskID
	Root   TaskID
	// ScheduledFor is the cron occurrence that admitted the task.
	ScheduledFor *time.Time
	// SubmittedBy is the user whose request admitted the task, or the root
	// of its call graph.
	SubmittedBy *identity.UserID
	// Container ran the latest attempt.
	Container *ContainerID
	// NextAttemptAt is when a queued task that already ran is due again.
	NextAttemptAt *time.Time
	Pending       *PendingProgress
	CreatedAt     time.Time
	StartedAt     *time.Time
	FinishedAt    *time.Time
	Failure       *Failure
}

// GetTask reads a task in workspace. With wait above zero it holds until the
// task is terminal, wait passes or ctx ends, and returns the latest state.
func (e *Execution) GetTask(ctx context.Context, listener *database.Listener, workspace identity.WorkspaceID, id TaskID, wait time.Duration) (Task, error) {
	task, _, err := rereadOnWake(ctx, listener, database.ChannelTask, []string{id.String()}, deadlineIn(wait),
		func() (reading[Task], error) {
			task, err := e.readTask(ctx, workspace, id)
			return reading[Task]{result: task, done: task.Status.Terminal()}, err
		})
	return task, err
}

const minRecheckDelay = 10 * time.Millisecond

type reading[T any] struct {
	result    T
	done      bool
	recheckAt *time.Time
}

func rereadOnWake[T any](ctx context.Context, listener *database.Listener, channel database.Channel, keys []string, deadline *time.Time,
	read func() (reading[T], error),
) (result T, done bool, err error) {
	if passed(deadline) {
		r, err := read()
		return r.result, r.done, err
	}
	wake, cancel := listener.Subscribe(channel, keys...)
	defer cancel()
	for {
		r, err := read()
		if err != nil || r.done || passed(deadline) {
			return r.result, r.done, err
		}
		select {
		case <-wake:
		case <-nextRead(deadline, r.recheckAt):
		case <-ctx.Done():
			return r.result, false, nil
		}
	}
}

func deadlineIn(d time.Duration) *time.Time {
	return new(time.Now().Add(d))
}

func passed(deadline *time.Time) bool {
	return deadline != nil && !deadline.After(time.Now())
}

func nextRead(deadline, recheckAt *time.Time) <-chan time.Time {
	if deadline == nil && recheckAt == nil {
		return nil
	}
	delay := time.Duration(math.MaxInt64)
	if deadline != nil {
		delay = time.Until(*deadline)
	}
	if recheckAt != nil {
		delay = min(delay, max(time.Until(*recheckAt), minRecheckDelay))
	}
	return time.After(delay)
}

// FinishedTask is a finished task with its result when the result comes
// inline.
type FinishedTask struct {
	Task   Task
	Result *Result
	// ResultOmitted means the task has a result that did not fit the inline
	// budget; TaskResult reads it.
	ResultOmitted bool
}

// TaskWait is what WaitTasks found among the requested tasks.
type TaskWait struct {
	Finished []FinishedTask
	// Missing are the requested ids the workspace has no task for.
	Missing []TaskID
}

const (
	maxInlineResult  = 256 << 10
	maxInlineResults = 4 << 20
)

// WaitTasks returns the finished tasks among ids and the ids the workspace
// has no task for, each in the order of ids. With wait above zero it holds
// until it finds either, wait passes or ctx ends.
func (e *Execution) WaitTasks(ctx context.Context, listener *database.Listener, workspace identity.WorkspaceID, ids []TaskID, wait time.Duration) (TaskWait, error) {
	keys := database.IDs[uuid.UUID](ids)
	var missing []TaskID
	found, _, err := rereadOnWake(ctx, listener, database.ChannelTaskFinished, uuidStrings(keys), deadlineIn(wait),
		func() (reading[TaskWait], error) {
			if missing == nil {
				rows, err := e.queries.MissingTasks(ctx, MissingTasksParams{Ids: keys, WorkspaceID: uuid.UUID(workspace)})
				if err != nil {
					return reading[TaskWait]{}, fmt.Errorf("find missing tasks: %w", err)
				}
				missing = make([]TaskID, len(rows))
				for n, id := range rows {
					missing[n] = TaskID(id)
				}
			}
			finished, err := e.finishedTasks(ctx, workspace, keys)
			result := TaskWait{Finished: finished, Missing: missing}
			return reading[TaskWait]{result: result, done: len(finished) > 0 || len(missing) > 0}, err
		})
	return found, err
}

func (e *Execution) finishedTasks(ctx context.Context, workspace identity.WorkspaceID, ids []uuid.UUID) ([]FinishedTask, error) {
	rows, err := e.queries.FinishedTasks(ctx, FinishedTasksParams{
		Ids: ids, WorkspaceID: uuid.UUID(workspace), ResultMax: maxInlineResult, TotalMax: maxInlineResults,
	})
	if err != nil {
		return nil, fmt.Errorf("read finished tasks: %w", err)
	}
	finished := make([]FinishedTask, len(rows))
	for n, row := range rows {
		task, err := taskFrom(TaskViewsRow{
			ID: row.ID, AppName: row.AppName, FunctionName: row.FunctionName, ReleaseID: row.ReleaseID,
			Version: row.Version, Status: row.Status, AttemptCount: row.AttemptCount, MaxAttempts: row.MaxAttempts,
			Preemptions: row.Preemptions, ParentTaskID: row.ParentTaskID, RootTaskID: row.RootTaskID, AvailableAt: row.AvailableAt,
			CreatedAt: row.CreatedAt, StartedAt: row.StartedAt, FinishedAt: row.FinishedAt,
			Failure: row.Failure, ScheduledFor: row.ScheduledFor, ContainerIds: row.ContainerIds,
		})
		if err != nil {
			return nil, err
		}
		finished[n].Task = task
		switch {
		case row.Encoding == nil:
		case row.Inline:
			finished[n].Result = &Result{
				Payload: Payload{Encoding: Encoding(*row.Encoding), Data: row.Data, Display: row.Display}, App: row.AppID, Workload: row.WorkloadID,
			}
		default:
			finished[n].ResultOmitted = true
		}
	}
	return finished, nil
}

func (e *Execution) readTask(ctx context.Context, workspace identity.WorkspaceID, id TaskID) (Task, error) {
	tasks, err := e.taskViews(ctx, workspace, []uuid.UUID{uuid.UUID(id)})
	if err != nil {
		return Task{}, err
	}
	if len(tasks) == 0 {
		return Task{}, ErrNotFound
	}
	return tasks[0], nil
}

func (e *Execution) taskViews(ctx context.Context, workspace identity.WorkspaceID, ids []uuid.UUID) ([]Task, error) {
	rows, err := e.queries.TaskViews(ctx, TaskViewsParams{Ids: ids, WorkspaceID: uuid.UUID(workspace)})
	if err != nil {
		return nil, fmt.Errorf("read tasks: %w", err)
	}
	tasks := make([]Task, len(rows))
	for n, row := range rows {
		if tasks[n], err = taskFrom(row); err != nil {
			return nil, err
		}
	}
	if err := e.addPending(ctx, tasks); err != nil {
		return nil, err
	}
	return tasks, nil
}

func taskFrom(row TaskViewsRow) (Task, error) {
	task := Task{
		ID: TaskID(row.ID), App: row.AppName, Function: row.FunctionName, Release: row.ReleaseID,
		Version: row.Version, Status: TaskStatus(row.Status),
		Attempts: int(row.AttemptCount), MaxAttempts: int(row.MaxAttempts), Preemptions: int(row.Preemptions),
		Parent: (*TaskID)(row.ParentTaskID), Root: TaskID(row.ID), ScheduledFor: row.ScheduledFor,
		SubmittedBy: (*identity.UserID)(row.SubmittedBy), CreatedAt: row.CreatedAt, StartedAt: row.StartedAt, FinishedAt: row.FinishedAt,
	}
	if row.RootTaskID != nil {
		task.Root = TaskID(*row.RootTaskID)
	}
	if len(row.ContainerIds) > 0 {
		c := ContainerID(row.ContainerIds[0])
		task.Container = &c
	}
	if task.Status == TaskQueued && task.Attempts > 0 {
		at := row.AvailableAt
		task.NextAttemptAt = &at
	}
	if row.Failure != nil {
		task.Failure = &Failure{}
		if err := json.Unmarshal(row.Failure, task.Failure); err != nil {
			return Task{}, fmt.Errorf("decode task failure: %w", err)
		}
	}
	return task, nil
}

// TaskFilter narrows ListTasks.
type TaskFilter struct {
	App *string
	// Function requires App.
	Function *string
	Status   *TaskStatus
	// RootOnly leaves out tasks spawned by other tasks.
	RootOnly bool
	// Search matches a task id prefix or part of the function name.
	Search *string
	// Version is a deployed version of Function, and requires it.
	Version *int
}

// TaskPage is one page of tasks, newest first.
type TaskPage struct {
	Tasks []Task
	Next  string
}

// ListTasks returns the workspace's tasks newest first, after the cursor.
// Queued tasks carry their pending progress.
func (e *Execution) ListTasks(ctx context.Context, workspace identity.WorkspaceID, filter TaskFilter, limit int, cursor string) (TaskPage, error) {
	before := uuid.Max
	if err := apitypes.DecodeCursor(cursor, &before); err != nil {
		return TaskPage{}, err
	}
	if filter.Function != nil && filter.App == nil {
		return TaskPage{}, fmt.Errorf("%w: function needs app", ErrInvalidFilter)
	}
	if filter.Version != nil && filter.Function == nil {
		return TaskPage{}, fmt.Errorf("%w: version needs function", ErrInvalidFilter)
	}
	size := database.PageSize[int32](limit)
	ids, err := e.searchTaskIDs(ctx, workspace, filter, before, size+1)
	if err != nil {
		return TaskPage{}, fmt.Errorf("list tasks: %w", err)
	}
	page := TaskPage{Tasks: []Task{}}
	ids, more := database.Page(ids, size)
	if more {
		page.Next = apitypes.EncodeCursor(ids[len(ids)-1])
	}
	if len(ids) == 0 {
		return page, nil
	}
	if page.Tasks, err = e.taskViews(ctx, workspace, ids); err != nil {
		return TaskPage{}, err
	}
	return page, nil
}

func (e *Execution) searchTaskIDs(ctx context.Context, workspace identity.WorkspaceID, filter TaskFilter, before uuid.UUID, rows int32) ([]uuid.UUID, error) {
	byStatus := filter.Status != nil || filter.RootOnly
	var statuses []string
	for _, status := range taskStatuses() {
		if filter.Status == nil || status == *filter.Status {
			statuses = append(statuses, string(status))
		}
	}
	spawned := []bool{false, true}
	if filter.RootOnly {
		spawned = []bool{false}
	}
	search := ""
	if filter.Search != nil {
		search = strings.ToLower(*filter.Search)
	}
	if filter.App == nil && search == "" {
		if byStatus {
			return e.queries.WorkspaceTaskIDsByStatus(ctx, WorkspaceTaskIDsByStatusParams{
				Statuses: statuses, Spawned: spawned, WorkspaceID: uuid.UUID(workspace), Before: before, MaxRows: rows,
			})
		}
		return e.queries.WorkspaceTaskIDs(ctx, WorkspaceTaskIDsParams{WorkspaceID: uuid.UUID(workspace), Before: before, MaxRows: rows})
	}
	workloads, err := e.queries.ListingWorkloads(ctx, ListingWorkloadsParams{
		Version: filter.Version, WorkspaceID: uuid.UUID(workspace), App: filter.App, Function: filter.Function,
	})
	if err != nil {
		return nil, fmt.Errorf("find workloads: %w", err)
	}
	var named, others, releases []uuid.UUID
	for _, w := range workloads {
		key := w.ID
		if filter.Version != nil {
			if w.ReleaseID == nil {
				continue
			}
			key = *w.ReleaseID
			releases = append(releases, key)
		}
		if strings.Contains(strings.ToLower(w.Name), search) {
			named = append(named, key)
		} else {
			others = append(others, w.ID)
		}
	}
	var ids []uuid.UUID
	switch {
	case len(named) == 0:
	case filter.Version != nil:
		ids, err = e.queries.ReleaseTaskIDs(ctx, ReleaseTaskIDsParams{
			ReleaseIds: named, Statuses: statuses, Spawned: spawned, Before: before, MaxRows: rows,
		})
	case byStatus:
		ids, err = e.queries.WorkloadTaskIDsByStatus(ctx, WorkloadTaskIDsByStatusParams{
			WorkloadIds: named, Statuses: statuses, Spawned: spawned, Before: before, MaxRows: rows,
		})
	default:
		ids, err = e.queries.WorkloadTaskIDs(ctx, WorkloadTaskIDsParams{WorkloadIds: named, Before: before, MaxRows: rows})
	}
	if err != nil {
		return nil, err
	}
	low, high, ok := idPrefixRange(search)
	if len(others) == 0 || !ok {
		return ids, nil
	}
	prefixed, err := e.queries.WorkloadTaskIDsInRange(ctx, WorkloadTaskIDsInRangeParams{
		WorkloadIds: others, IDLow: low, IDHigh: high, Before: before,
		Statuses: statuses, Spawned: spawned, ReleaseIds: releases, MaxRows: rows,
	})
	if err != nil {
		return nil, err
	}
	return newest(append(ids, prefixed...), int(rows)), nil
}

func newest(ids []uuid.UUID, n int) []uuid.UUID {
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return bytes.Compare(b[:], a[:]) })
	ids = slices.Compact(ids)
	return ids[:min(len(ids), n)]
}

func idPrefixRange(prefix string) (uuid.UUID, uuid.UUID, bool) {
	const zeros = "00000000-0000-0000-0000-000000000000"
	if len(prefix) > len(zeros) {
		return uuid.UUID{}, uuid.UUID{}, false
	}
	for i, c := range prefix {
		if (zeros[i] == '-') != (c == '-') || c != '-' && !strings.ContainsRune("0123456789abcdef", c) {
			return uuid.UUID{}, uuid.UUID{}, false
		}
	}
	rest := zeros[len(prefix):]
	low, errLow := uuid.Parse(prefix + rest)
	high, errHigh := uuid.Parse(prefix + strings.ReplaceAll(rest, "0", "f"))
	if errLow != nil || errHigh != nil {
		return uuid.UUID{}, uuid.UUID{}, false
	}
	return low, high, true
}

// Result is the value a succeeded task returned and the function that
// returned it.
type Result struct {
	Payload
	App, Workload uuid.UUID
}

// TaskResult returns the value a succeeded task returned.
func (e *Execution) TaskResult(ctx context.Context, workspace identity.WorkspaceID, id TaskID) (Result, error) {
	row, err := e.queries.TaskResult(ctx, TaskResultParams{ID: uuid.UUID(id), WorkspaceID: uuid.UUID(workspace)})
	if errors.Is(err, pgx.ErrNoRows) {
		return Result{}, ErrNotFound
	}
	if err != nil {
		return Result{}, fmt.Errorf("read task result: %w", err)
	}
	if !TaskStatus(row.Status).Terminal() {
		return Result{}, ErrTaskNotFinished
	}
	if row.Encoding == nil {
		return Result{}, fmt.Errorf("%w: task %s", ErrNoResult, row.Status)
	}
	return Result{
		Payload: Payload{Encoding: Encoding(*row.Encoding), Data: row.Data, Display: row.Display}, App: row.AppID, Workload: row.WorkloadID,
	}, nil
}

// RerunTask submits the task's input again, with the same upstream tasks, to
// the release it ran on, as a task by starts. Admission applies as for any
// submit, grantPickled included.
func (e *Execution) RerunTask(ctx context.Context, workspace identity.WorkspaceID, id TaskID, by *identity.UserID, grantPickled func(apitypes.WorkloadSpec) error) (Task, error) {
	row, err := e.queries.TaskForRerun(ctx, TaskForRerunParams{ID: uuid.UUID(id), WorkspaceID: uuid.UUID(workspace)})
	if errors.Is(err, pgx.ErrNoRows) {
		return Task{}, ErrNotFound
	}
	if err != nil {
		return Task{}, fmt.Errorf("read task: %w", err)
	}
	deps := make([]TaskID, len(row.DependsOn))
	for n, d := range row.DependsOn {
		deps[n] = TaskID(d)
	}
	release := row.ReleaseID
	tasks, err := e.Submit(ctx, SubmitRequest{
		Workspace: workspace, App: row.AppName, Function: row.FunctionName, Release: &release, SubmittedBy: by, GrantPickled: grantPickled,
		Inputs: []TaskInput{{Payload: Payload{Encoding: Encoding(row.Encoding), Data: row.Data}, DependsOn: deps}},
	})
	if err != nil {
		return Task{}, err
	}
	return tasks[0], nil
}
