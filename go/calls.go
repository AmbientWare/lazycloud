package lazycloud

import (
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"slices"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

const maxDependencies = 100

// Args are a call's arguments by name. A *Call among them, at any depth,
// arrives as its value.
type Args map[string]any

// Lookup is a function another program deployed, in any language. Its calls
// run the active release.
func Lookup[In, Out any](app, name string) *Function[In, Out] {
	return &Function[In, Out]{app: NewApp(app), kind: api.WorkloadKindFunction, name: name}
}

// Local runs the handler in this process.
func (f *Function[In, Out]) Local(ctx context.Context, in In) (Out, error) {
	if f.handler == nil {
		var none Out
		return none, &FunctionOperationError{Message: fmt.Sprintf("function %s.%s was looked up; it has no handler to run here", f.app.name, f.name)}
	}
	return f.handler(ctx, in)
}

// Remote runs one call on the platform and returns its value. It prints what
// the call prints, and cancels the call when ctx ends or the connection stays
// lost.
//
// Outside a container it runs the working tree, which the lazycloud CLI
// prepares once per process, or a running preview of the function.
func (f *Function[In, Out]) Remote(ctx context.Context, in In) (Out, error) {
	var none Out
	c, err := f.caller(ctx)
	if err != nil {
		return none, err
	}
	input, err := c.conn.input(in)
	if err != nil {
		return none, err
	}
	task, raw, err := c.run(ctx, input)
	if err != nil {
		return none, err
	}
	return readValue[Out](task, raw)
}

// Spawn submits one call and returns without waiting for it.
func (f *Function[In, Out]) Spawn(ctx context.Context, in In) (*Call[Out], error) {
	return f.spawn(ctx, in)
}

// SpawnArgs is Spawn with arguments that may be other calls. The call starts
// once those succeeded, and fails if one does.
func (f *Function[In, Out]) SpawnArgs(ctx context.Context, args Args) (*Call[Out], error) {
	return f.spawn(ctx, args)
}

func (f *Function[In, Out]) spawn(ctx context.Context, arguments any) (*Call[Out], error) {
	c, err := f.caller(ctx)
	if err != nil {
		return nil, err
	}
	task, err := c.submitOne(ctx, arguments)
	if err != nil {
		return nil, err
	}
	return &Call[Out]{ref: task}, nil
}

// SpawnMap submits a call for each input and returns them in order. When only
// the first inputs were submitted the error is a MapSubmissionError with their
// tasks. When ctx ends the submitted calls are cancelled.
func (f *Function[In, Out]) SpawnMap(ctx context.Context, inputs []In) ([]*Call[Out], error) {
	c, err := f.caller(ctx)
	if err != nil {
		return nil, err
	}
	tasks, err := submitAll(ctx, c, inputs)
	if err != nil {
		return nil, err
	}
	calls := make([]*Call[Out], len(tasks))
	for n, task := range tasks {
		calls[n] = &Call[Out]{ref: task}
	}
	return calls, nil
}

// Map runs a call for each input and yields their values in the inputs' order.
// A failed call yields its error and the rest follow. When ctx ends the calls
// not yet yielded are cancelled; leaving the loop early lets them run.
func (f *Function[In, Out]) Map(ctx context.Context, inputs []In) iter.Seq2[Out, error] {
	return func(yield func(Out, error) bool) {
		var none Out
		c, err := f.caller(ctx)
		if err != nil {
			yield(none, err)
			return
		}
		tasks, err := submitAll(ctx, c, inputs)
		if err != nil {
			yield(none, err)
			return
		}
		results := inOrder(tasks)
		for n, task := range tasks {
			raw, err := results.next(ctx)
			if ctx.Err() != nil {
				yield(none, errors.Join(cause(ctx), c.cancel(ctx, tasks[n:])))
				return
			}
			value := none
			if err == nil {
				value, err = readValue[Out](task, raw)
			}
			if !yield(value, err) || results.lost {
				return
			}
		}
	}
}

func (f *Function[In, Out]) caller(ctx context.Context) (caller, error) {
	conn, err := connect(ctx)
	if err != nil {
		return caller{}, err
	}
	if err := refuseWhileDescribing(); err != nil {
		return caller{}, err
	}
	c := caller{conn: conn, app: f.app.name, name: f.name, parent: parentTask(ctx)}
	if f.handler != nil && IsLocal() {
		release, err := f.workingRelease(ctx, conn)
		if err != nil {
			return caller{}, err
		}
		c.release = &release
	}
	return c, nil
}

func refuseWhileDescribing() error {
	if environment(describeEnv) == "" {
		return nil
	}
	return &FunctionOperationError{Message: "a remote call or a deploy was made while the program describes its apps; make it from Main's run function"}
}

// parentTask is the task whose handler makes a call, or nil outside of one.
func parentTask(ctx context.Context) *uuid.UUID {
	id, err := uuid.Parse(TaskID(ctx))
	if err != nil {
		return nil
	}
	return &id
}

// workingRelease is what a call from this machine runs: a preview of the
// function when one is running, or the working tree.
func (f *Function[In, Out]) workingRelease(ctx context.Context, conn platform) (uuid.UUID, error) {
	running, err := conn.runningPreview(ctx, f.app.name, api.PreviewKindFunction, f.name)
	if err != nil {
		return uuid.Nil, err
	}
	if running != nil {
		return running.ID, nil
	}
	return f.app.workingTree(ctx, conn, selector(f.identity()))
}

// caller calls one function, whatever language it is written in. Its calls
// run release, or the active one as children of parent.
type caller struct {
	conn    platform
	app     string
	name    string
	release *uuid.UUID
	parent  *uuid.UUID
}

func (c caller) path(operation string) []string {
	return []string{"apps", c.app, "workloads", string(api.WorkloadKindFunction), c.name, operation}
}

func (c caller) refused(err error) error {
	if hasCode(err, CodeNotFound) {
		return &FunctionNotDeployedError{App: c.app, Function: c.name, Workspace: c.conn.workspace}
	}
	return err
}

func (c caller) cancel(ctx context.Context, tasks []taskRef) error {
	ids := make([]uuid.UUID, len(tasks))
	for n, task := range tasks {
		ids[n] = task.id
	}
	return c.conn.cancelTasks(ctx, ids)
}

type dependency interface{ dependency() taskRef }

func (c *Call[Out]) dependency() taskRef { return c.ref }

// MarshalJSON refuses: only an argument of SpawnArgs can be another call.
func (c *Call[Out]) MarshalJSON() ([]byte, error) {
	return nil, errors.New("a Call can only be passed as an argument of SpawnArgs")
}

// input encodes a call's arguments. A call among them becomes a reference to
// its task, which the platform replaces with the task's value.
func (c platform) input(arguments any) (api.TaskInput, error) {
	var dependsOn []uuid.UUID
	reference := jsonv2.MarshalToFunc(func(encoder *jsontext.Encoder, d dependency) error {
		task := d.dependency()
		if task.conn.endpoint != c.endpoint || task.conn.workspace != c.workspace {
			return fmt.Errorf("task %s belongs to workspace %s, not %s", task.id, task.conn.workspace, c.workspace)
		}
		if !slices.Contains(dependsOn, task.id) {
			dependsOn = append(dependsOn, task.id)
		}
		return jsonv2.MarshalEncode(encoder, map[string]string{"$task": task.id.String()})
	})
	named, err := jsonv2.Marshal(arguments, jsonv2.WithMarshalers(reference))
	if err != nil {
		return api.TaskInput{}, fmt.Errorf("encode the call's input: %w", err)
	}
	if jsontext.Value(named).Kind() != jsontext.KindBeginObject {
		return api.TaskInput{}, fmt.Errorf("encode the call's input: %T is not a struct or a map of arguments", arguments)
	}
	if len(dependsOn) > maxDependencies {
		return api.TaskInput{}, fmt.Errorf("a call can depend on at most %d other calls, not %d", maxDependencies, len(dependsOn))
	}
	input := api.TaskInput{Value: slices.Concat([]byte(`{"args":[],"kwargs":`), named, []byte("}"))}
	if len(dependsOn) > 0 {
		input.DependsOn = &dependsOn
	}
	return input, nil
}

func submitAll[In any](ctx context.Context, c caller, arguments []In) ([]taskRef, error) {
	inputs := make([]api.TaskInput, len(arguments))
	for n, given := range arguments {
		input, err := c.conn.input(given)
		if err != nil {
			return nil, fmt.Errorf("input %d: %w", n, err)
		}
		inputs[n] = input
	}
	return c.submit(ctx, inputs)
}

func (c caller) submitOne(ctx context.Context, arguments any) (taskRef, error) {
	tasks, err := submitAll(ctx, c, []any{arguments})
	if err != nil {
		return taskRef{}, err
	}
	return tasks[0], nil
}

// submit admits the inputs in batches. A batch whose answer was lost may have
// been admitted, so none is ever sent twice.
func (c caller) submit(ctx context.Context, inputs []api.TaskInput) ([]taskRef, error) {
	if ctx.Err() != nil {
		return nil, cause(ctx)
	}
	var tasks []taskRef
	for batch := range slices.Chunk(inputs, maxTaskBatch) {
		request := api.SubmitTasksRequest{Inputs: batch, ReleaseID: c.release, ParentTaskID: c.parent}
		// The answer is awaited after ctx ends too: it names what to cancel.
		admitted, err := fetch[api.SubmitTasksResponse](context.WithoutCancel(ctx), c.conn, apiRequest{
			method: http.MethodPost, path: c.path("tasks"), body: request,
		})
		for _, task := range admitted.Tasks {
			tasks = append(tasks, taskRef{id: task.ID, conn: c.conn})
		}
		if ctx.Err() != nil {
			return nil, errors.Join(cause(ctx), err, c.cancel(ctx, tasks))
		}
		if err == nil && len(admitted.Tasks) != len(batch) {
			err = &FunctionOperationError{Message: fmt.Sprintf("the platform admitted %d of %d calls", len(admitted.Tasks), len(batch))}
		}
		if err != nil && len(tasks) == 0 {
			return nil, c.refused(err)
		}
		if err != nil {
			partial := &MapSubmissionError{Requested: len(inputs), Err: c.refused(err)}
			for _, task := range tasks {
				partial.Submitted = append(partial.Submitted, &Task{ref: task})
			}
			return nil, partial
		}
	}
	return tasks, nil
}

// run admits one call and follows it to its value, cancelling it when
// following fails.
func (c caller) run(ctx context.Context, input api.TaskInput) (taskRef, jsontext.Value, error) {
	if ctx.Err() != nil {
		return taskRef{}, nil, cause(ctx)
	}
	// The admission is awaited after ctx ends too: it names what to cancel.
	streaming, stop := context.WithCancel(context.WithoutCancel(ctx))
	defer stop()
	events, err := c.conn.stream(streaming, apiRequest{
		method: http.MethodPost, path: c.path("run"),
		body: api.RunTaskRequest{Input: input, ReleaseID: c.release, ParentTaskID: c.parent},
	})
	if err != nil {
		return taskRef{}, nil, c.refused(err)
	}
	defer events.close()
	var admitted api.TaskRunEvent
	if err := events.next(&admitted); err != nil && !errors.Is(err, io.EOF) {
		return taskRef{}, nil, err
	}
	if admitted.Task == nil {
		return taskRef{}, nil, &FunctionOperationError{Message: "the run ended before it named the admitted task"}
	}
	task := taskRef{id: admitted.Task.ID, conn: c.conn}
	defer context.AfterFunc(ctx, stop)()
	view, value, err := task.follow(ctx, events)
	if err != nil {
		if ctx.Err() != nil {
			err = cause(ctx)
		}
		return task, nil, errors.Join(err, c.cancel(ctx, []taskRef{task}))
	}
	if err := outcomeError(view); err != nil {
		return task, nil, err
	}
	if value == nil {
		value, err = task.storedValue(ctx)
	}
	return task, value, err
}

// follow prints a running call's output until it finished. A stream that was
// lost is taken up again from the task's log.
func (t taskRef) follow(ctx context.Context, events *lines) (TaskInfo, jsontext.Value, error) {
	defer t.watchQueued(ctx)()
	var printed int64
	for {
		var event api.TaskRunEvent
		err := events.next(&event)
		if errors.Is(err, io.EOF) || (err != nil && isTransient(err) && ctx.Err() == nil) {
			break
		}
		if err != nil {
			return TaskInfo{}, nil, err
		}
		if event.Log != nil {
			printed = event.Log.ID
			if err := printEntry(callOutput(ctx), *event.Log); err != nil {
				return TaskInfo{}, nil, err
			}
		}
		if event.Task != nil && finished(*event.Task) {
			if event.Result == nil {
				return *event.Task, nil, nil
			}
			return *event.Task, event.Result.Value, nil
		}
	}
	for entry, err := range t.logs(ctx, LogQuery{After: printed, Follow: true}) {
		if err != nil {
			return TaskInfo{}, nil, err
		}
		if err := printEntry(callOutput(ctx), entry); err != nil {
			return TaskInfo{}, nil, err
		}
	}
	view, err := t.wait(ctx)
	return view, nil, err
}
