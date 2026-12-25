package lazycloud

import (
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

const (
	maxTaskBatch = 1000
	maxBuffered  = 64 << 20
	outputTail   = 100
	cancelWait   = 30 * time.Second
)

// TaskInfo is a task as the platform describes it.
type TaskInfo = api.Task

// TaskStatus is where a task is in its life.
type TaskStatus = api.TaskStatus

const (
	TaskQueued    TaskStatus = api.TaskStatusQueued
	TaskRunning   TaskStatus = api.TaskStatusRunning
	TaskSucceeded TaskStatus = api.TaskStatusSucceeded
	TaskFailed    TaskStatus = api.TaskStatusFailed
	TaskCancelled TaskStatus = api.TaskStatusCancelled
)

func finished(task TaskInfo) bool {
	return task.Status == TaskSucceeded || task.Status == TaskFailed || task.Status == TaskCancelled
}

// taskRef is a task and where to ask about it.
type taskRef struct {
	id   uuid.UUID
	conn platform
}

// Call is a submitted task whose value has type Out. Given as an argument of
// SpawnArgs, it arrives there as its value: the platform starts the other task
// after this one succeeds.
type Call[Out any] struct{ ref taskRef }

// Task is a submitted task whose value is read as JSON.
type Task = Call[jsontext.Value]

// TaskResult is a task's state, with its value when it succeeded.
type TaskResult[Out any] struct {
	Task  TaskInfo
	Value Out
}

// Err is why there is no value: a RemoteTaskError, a TaskCancelledError, or
// that the task has not finished. It is nil when the task succeeded.
func (r TaskResult[Out]) Err() error { return outcomeError(r.Task) }

func outcomeError(task TaskInfo) error {
	switch task.Status {
	case TaskSucceeded:
		return nil
	case TaskCancelled:
		return &TaskCancelledError{TaskID: task.Id.String()}
	case TaskFailed:
		failure := &RemoteTaskError{TaskID: task.Id.String(), Kind: FailureSystem, Message: "no failure was recorded"}
		if recorded := task.Failure; recorded != nil {
			failure.Kind, failure.Message = FailureKind(recorded.Kind), recorded.Message
			failure.Type, failure.Traceback = text(recorded.Type), text(recorded.Traceback)
		}
		return failure
	case TaskQueued, TaskRunning:
	}
	return &FunctionOperationError{Message: fmt.Sprintf("task %s has not finished: it is %s", task.Id, task.Status)}
}

func text(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// TaskFromID reconnects to a task of the selected workspace.
func TaskFromID(ctx context.Context, id string) (*Task, error) {
	conn, err := connect(ctx)
	if err != nil {
		return nil, err
	}
	parsed, err := uuid.Parse(id)
	if err != nil {
		return nil, &TaskNotFoundError{TaskID: id}
	}
	return &Task{ref: taskRef{id: parsed, conn: conn}}, nil
}

// ID is the task's id.
func (c *Call[Out]) ID() string { return c.ref.id.String() }

// Info is the task's current state.
func (c *Call[Out]) Info(ctx context.Context) (TaskInfo, error) { return c.ref.view(ctx, 0) }

// Get waits for the call to finish and returns its value, or its failure as a
// RemoteTaskError or TaskCancelledError. When ctx ends first the task keeps
// running.
func (c *Call[Out]) Get(ctx context.Context) (Out, error) {
	result, err := c.Wait(ctx)
	if err == nil {
		err = result.Err()
	}
	return result.Value, err
}

// Wait is Get for a caller that wants the task's state too: the error is only
// that of waiting.
func (c *Call[Out]) Wait(ctx context.Context) (TaskResult[Out], error) {
	view, err := c.ref.wait(ctx)
	if err != nil {
		return TaskResult[Out]{Task: view}, err
	}
	return c.result(ctx, view)
}

// Result is the task as it is now, without waiting for it to finish.
func (c *Call[Out]) Result(ctx context.Context) (TaskResult[Out], error) {
	view, err := c.Info(ctx)
	if err != nil {
		return TaskResult[Out]{Task: view}, err
	}
	return c.result(ctx, view)
}

func (c *Call[Out]) result(ctx context.Context, view TaskInfo) (TaskResult[Out], error) {
	result := TaskResult[Out]{Task: view}
	if view.Status != TaskSucceeded {
		return result, nil
	}
	raw, err := c.ref.storedValue(ctx)
	if err != nil {
		return result, err
	}
	result.Value, err = readValue[Out](c.ref, raw)
	return result, err
}

// Logs yields the task's log.
func (c *Call[Out]) Logs(ctx context.Context, q LogQuery) iter.Seq2[LogEntry, error] {
	return c.ref.logs(ctx, q)
}

// Output is the end of what the task printed.
func (c *Call[Out]) Output(ctx context.Context) (string, error) {
	var output strings.Builder
	for entry, err := range c.Logs(ctx, LogQuery{Tail: outputTail}) {
		if err != nil {
			return "", err
		}
		output.WriteString(strings.TrimSuffix(entry.Data, "\n") + "\n")
	}
	return output.String(), nil
}

// Cancel stops the task if it has not finished.
func (c *Call[Out]) Cancel(ctx context.Context) (TaskInfo, error) {
	view, err := retry(ctx, c.ref.conn.reads(), func() (TaskInfo, error) {
		return fetch[TaskInfo](ctx, c.ref.conn, apiRequest{method: http.MethodPost, path: []string{"tasks", c.ID(), "cancel"}})
	})
	return view, c.ref.refused(err)
}

// Rerun submits the call's input again, to the release it ran on.
func (c *Call[Out]) Rerun(ctx context.Context) (*Call[Out], error) {
	view, err := fetch[TaskInfo](ctx, c.ref.conn, apiRequest{method: http.MethodPost, path: []string{"tasks", c.ID(), "rerun"}})
	if err != nil {
		return nil, c.ref.refused(err)
	}
	return &Call[Out]{ref: taskRef{id: view.Id, conn: c.ref.conn}}, nil
}

// Gather waits for every call and returns their values in order. The value of
// a call that failed is zero, and the error joins every failure.
func Gather[Out any](ctx context.Context, calls ...*Call[Out]) ([]Out, error) {
	values := make([]Out, len(calls))
	refs := make([]taskRef, len(calls))
	for n, call := range calls {
		refs[n] = call.ref
	}
	var failures []error
	results := inOrder(refs)
	for n := range calls {
		raw, err := results.next(ctx)
		if err == nil {
			values[n], err = readValue[Out](refs[n], raw)
		}
		if err != nil {
			failures = append(failures, err)
		}
		if results.lost {
			break
		}
	}
	return values, errors.Join(failures...)
}

func readValue[Out any](task taskRef, raw jsontext.Value) (Out, error) {
	var value Out
	if _, nothing := any(value).(None); nothing {
		return value, nil
	}
	if err := jsonv2.Unmarshal(raw, &value); err != nil {
		return value, &FunctionOperationError{
			Message: fmt.Sprintf("task %s succeeded, but its result does not fit the declared type", task.id), Err: err,
		}
	}
	return value, nil
}

// view reads the task, giving it up to hold to finish.
func (t taskRef) view(ctx context.Context, hold time.Duration) (TaskInfo, error) {
	r := holding(apiRequest{method: http.MethodGet, path: []string{"tasks", t.id.String()}}, hold)
	view, err := retry(ctx, t.conn.reads(), func() (TaskInfo, error) { return fetch[TaskInfo](ctx, t.conn, r) })
	return view, t.refused(err)
}

func (t taskRef) refused(err error) error {
	if hasCode(err, CodeNotFound) {
		return &TaskNotFoundError{TaskID: t.id.String()}
	}
	return err
}

// wait reads the task until it finished.
func (t taskRef) wait(ctx context.Context) (TaskInfo, error) {
	progress := observedProgress(ctx, t.id)
	hold := maxHold
	if progress != nil {
		hold = pendingPoll
	}
	for {
		view, err := t.view(ctx, hold)
		if err != nil {
			return view, err
		}
		progress.update(view.Pending)
		if finished(view) {
			return view, nil
		}
		hold = maxHold
		if progress != nil && view.Status == TaskQueued {
			hold = pendingPoll
		}
	}
}

func holding(r apiRequest, hold time.Duration) apiRequest {
	if hold > 0 {
		r.hold = hold
		r.query = query("wait_seconds", strconv.Itoa(int(hold/time.Second)))
	}
	return r
}

func (t taskRef) logs(ctx context.Context, q LogQuery) iter.Seq2[LogEntry, error] {
	return func(yield func(LogEntry, error) bool) {
		for entry, err := range t.conn.logs(ctx, q, "tasks", t.id.String(), "logs") {
			if !yield(entry, t.refused(err)) {
				return
			}
		}
	}
}

func (t taskRef) storedValue(ctx context.Context) (jsontext.Value, error) {
	payload, err := retry(ctx, t.conn.reads(), func() (api.Payload, error) {
		return fetch[api.Payload](ctx, t.conn, apiRequest{method: http.MethodGet, path: []string{"tasks", t.id.String(), "result"}})
	})
	return payload.Value, t.refused(err)
}

// orderedResults reads the values of many tasks in the tasks' order.
type orderedResults struct {
	refs []taskRef
	// done holds what finished before its turn. A task listed twice is in it
	// until its last turn.
	done     map[taskRef]finishedTask
	uses     map[taskRef]int
	buffered int
	// lost is set once the platform could not be asked, which ends the read.
	lost bool
}

type finishedTask struct {
	value   jsontext.Value
	err     error
	omitted bool
}

func inOrder(refs []taskRef) *orderedResults {
	results := &orderedResults{refs: refs, done: map[taskRef]finishedTask{}, uses: map[taskRef]int{}}
	for _, ref := range refs {
		results.uses[ref]++
	}
	return results
}

// next waits for the next task and returns its value or its failure.
func (r *orderedResults) next(ctx context.Context) (jsontext.Value, error) {
	head := r.refs[0]
	progress := observedProgress(ctx, head.id)
	hold := maxHold
	if progress != nil {
		hold = pendingPoll
	}
	for {
		if _, ok := r.done[head]; ok {
			break
		}
		if err := r.round(ctx, hold); err != nil {
			r.lost = true
			return nil, err
		}
		if _, ok := r.done[head]; !ok && hold == pendingPoll {
			view, err := head.view(ctx, 0)
			if err != nil {
				r.lost = true
				return nil, err
			}
			progress.update(view.Pending)
			if view.Status != TaskQueued {
				hold = maxHold
			}
		}
	}
	progress.update(nil)
	result := r.done[head]
	r.refs = r.refs[1:]
	if r.uses[head]--; r.uses[head] == 0 {
		delete(r.done, head)
		r.buffered -= len(result.value)
	}
	if result.omitted {
		value, err := head.storedValue(ctx)
		return value, err
	}
	return result.value, result.err
}

// round asks once about the head and the unfinished tasks after it.
func (r *orderedResults) round(ctx context.Context, hold time.Duration) error {
	conn := r.refs[0].conn
	request := api.WaitTasksRequest{WaitSeconds: new(int(hold / time.Second))}
	asked := map[taskRef]bool{}
	for _, ref := range r.refs {
		if _, known := r.done[ref]; known || asked[ref] || ref.conn != conn {
			continue
		}
		asked[ref] = true
		request.TaskIds = append(request.TaskIds, ref.id)
		if len(request.TaskIds) == maxTaskBatch || r.buffered >= maxBuffered {
			break
		}
	}
	answer, err := retry(ctx, conn.reads(), func() (api.WaitTasksResponse, error) {
		return fetch[api.WaitTasksResponse](ctx, conn, apiRequest{
			method: http.MethodPost, path: []string{"tasks", "wait"}, body: request, hold: hold,
		})
	})
	if hasCode(err, CodeNotFound) {
		return &WorkspaceNotFoundError{Workspace: conn.workspace}
	}
	if err != nil {
		return err
	}
	for _, id := range answer.MissingTaskIds {
		r.done[taskRef{id: id, conn: conn}] = finishedTask{err: &TaskNotFoundError{TaskID: id.String()}}
	}
	for _, task := range answer.Tasks {
		result := finishedTask{err: outcomeError(task.Task), omitted: task.ResultOmitted}
		if task.Result != nil {
			result.value = task.Result.Value
			r.buffered += len(result.value)
		}
		r.done[taskRef{id: task.Task.Id, conn: conn}] = result
	}
	return nil
}

// cancelTasks stops the tasks that have not finished, also when ctx has ended.
func (c platform) cancelTasks(ctx context.Context, ids []uuid.UUID) error {
	ctx, stop := context.WithTimeout(context.WithoutCancel(ctx), cancelWait)
	defer stop()
	var failures []error
	for batch := range slices.Chunk(ids, maxTaskBatch) {
		_, err := retry(ctx, c.reads(), func() (api.StopTasksResponse, error) {
			return fetch[api.StopTasksResponse](ctx, c, apiRequest{
				method: http.MethodPost, path: []string{"tasks", "stop"}, body: api.StopTasksRequest{TaskIds: batch},
			})
		})
		if err != nil {
			failures = append(failures, &FunctionOperationError{
				Message: fmt.Sprintf("cancelling %d tasks from %s could not be confirmed", len(batch), batch[0]), Err: err,
			})
		}
	}
	return errors.Join(failures...)
}
