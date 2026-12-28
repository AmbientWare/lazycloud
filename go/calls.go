package lazycloud

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

const maxDependencies = 100

// Args are a call's arguments by name. A *Call among them, at any depth,
// arrives as its value.
type Args map[string]any

// Positional are a call's arguments by position, for a function in another
// language whose parameters take no name. A *Call among them arrives as its
// value.
type Positional []any

// Lookup is a function another program deployed, in any language, in the
// workspace each call's context selects.
//
// In is a struct whose fields are the function's parameters by JSON name, an
// Args or a Positional. A field tagged `args:"position"` is sent by position,
// and one tagged `args:"rest"`, a slice, as the positions that follow.
func Lookup[In, Out any](app, name string) DeployedFunction[In, Out] {
	return DeployedFunction[In, Out]{App: DeployedApp{Name: app}, Name: name}
}

// Local runs the handler in this process.
func (f *Function[In, Out]) Local(ctx context.Context, in In) (Out, error) {
	return f.handler(ctx, in)
}

// Remote runs one call on the platform and returns its value. It prints what
// the call prints and how it ended, with its task's ID, and cancels the call
// when ctx ends or the connection stays lost.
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

// SpawnArgs is Spawn with arguments that may be other calls: an Args, a
// Positional or a struct as Lookup takes. The call starts once those calls
// succeeded, and fails if one does.
func (f *Function[In, Out]) SpawnArgs(ctx context.Context, args any) (*Call[Out], error) {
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
	if len(inputs) == 0 {
		return nil, nil
	}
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
		if len(inputs) == 0 {
			return
		}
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

// Prepare uploads the working tree and returns the id of the release that runs
// it. Calls from this process run that release until it is prepared again,
// except while a preview of the function runs.
func (f *Function[In, Out]) Prepare(ctx context.Context) (string, error) {
	conn, err := connect(ctx)
	if err != nil {
		return "", err
	}
	return f.app.workingTree(ctx, conn, selector(f.identity()), true)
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

func parentTask(ctx context.Context) *string { return unlessZero(CurrentTaskID(ctx)) }

func (f *Function[In, Out]) workingRelease(ctx context.Context, conn platform) (string, error) {
	preview, running, err := conn.runningPreview(ctx, f.app.name, api.PreviewKindFunction, f.name)
	if err != nil {
		return "", err
	}
	if running {
		return preview.ID, nil
	}
	return f.app.workingTree(ctx, conn, selector(f.identity()), false)
}

type caller struct {
	conn    platform
	app     string
	name    string
	release *string
	parent  *string
}

func (c caller) path(operation string) []string {
	return []string{"apps", c.app, "workloads", string(KindFunction), c.name, operation}
}

func (c caller) refused(err error) error {
	if hasCode(err, CodeNotFound) {
		return &FunctionNotDeployedError{App: c.app, Function: c.name, Workspace: c.conn.workspace}
	}
	return err
}

func (c caller) cancel(ctx context.Context, tasks []taskRef) error {
	ids := make([]string, len(tasks))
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

func (c platform) input(arguments any) (api.TaskInput, error) {
	var dependsOn []string
	reference := jsonv2.MarshalToFunc(func(encoder *jsontext.Encoder, d dependency) error {
		task := d.dependency()
		if task.conn.endpoint != c.endpoint || task.conn.workspace != c.workspace {
			return fmt.Errorf("task %s belongs to workspace %s, not %s", task.id, task.conn.workspace, c.workspace)
		}
		if !slices.Contains(dependsOn, task.id) {
			dependsOn = append(dependsOn, task.id)
		}
		return jsonv2.MarshalEncode(encoder, map[string]string{"$task": task.id})
	})
	value, err := encodeArguments(arguments, reference)
	if err != nil {
		return api.TaskInput{}, err
	}
	if len(dependsOn) > maxDependencies {
		return api.TaskInput{}, fmt.Errorf("a call can depend on at most %d other calls, not %d", maxDependencies, len(dependsOn))
	}
	input := api.TaskInput{Value: value}
	if len(dependsOn) > 0 {
		input.DependsOn = &dependsOn
	}
	return input, nil
}

func encodeArguments(arguments any, marshalers ...*jsonv2.Marshalers) (jsontext.Value, error) {
	marshalers = append(marshalers, refusingBytes(errBytesInCalls))
	encoded, err := jsonv2.Marshal(arguments, jsonv2.WithMarshalers(jsonv2.JoinMarshalers(marshalers...)))
	if err != nil {
		return nil, fmt.Errorf("encode the call's input: %w", err)
	}
	positions, named, err := splitArguments(arguments, encoded)
	if err != nil {
		return nil, fmt.Errorf("encode the call's input: %w", err)
	}
	return slices.Concat([]byte(`{"args":`), positions, []byte(`,"kwargs":`), named, []byte("}")), nil
}

func splitArguments(arguments any, encoded jsontext.Value) (positions, named jsontext.Value, err error) {
	if _, positional := arguments.(Positional); positional && encoded.Kind() == jsontext.KindBeginArray {
		return encoded, jsontext.Value("{}"), nil
	}
	if encoded.Kind() != jsontext.KindBeginObject {
		return nil, nil, fmt.Errorf("%T is not a struct, an Args or a Positional", arguments)
	}
	t := reflect.TypeOf(arguments)
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return jsontext.Value("[]"), encoded, nil
	}
	var members map[string]jsontext.Value
	list, omitted := []jsontext.Value{}, ""
	for field := range t.Fields() {
		place, positional := field.Tag.Lookup("args")
		if !positional {
			continue
		}
		if members == nil {
			if err := jsonv2.Unmarshal(encoded, &members); err != nil {
				return nil, nil, err //nolint:wrapcheck // The caller names the step.
			}
		}
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		name = cmp.Or(name, field.Name)
		values := []jsontext.Value{}
		if value, given := members[name]; given && argumentPlace(place) == placeRest {
			if err := jsonv2.Unmarshal(value, &values); err != nil {
				return nil, nil, fmt.Errorf("%s is tagged args:\"rest\" and is not a list: %w", field.Name, err)
			}
		} else if given {
			values = append(values, value)
		} else if omitted == "" {
			omitted = field.Name
		}
		if len(values) > 0 && omitted != "" {
			return nil, nil, fmt.Errorf("%s is sent by position, after %s, which is not set", field.Name, omitted)
		}
		delete(members, name)
		list = append(list, values...)
	}
	if members == nil {
		return jsontext.Value("[]"), encoded, nil
	}
	if positions, err = jsonv2.Marshal(list); err == nil {
		named, err = jsonv2.Marshal(members, jsonv2.Deterministic(true))
	}
	return positions, named, err //nolint:wrapcheck // The caller names the step.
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

func (c caller) submit(ctx context.Context, inputs []api.TaskInput) ([]taskRef, error) {
	if ctx.Err() != nil {
		return nil, cause(ctx)
	}
	var tasks []taskRef
	for batch := range slices.Chunk(inputs, maxTaskBatch) {
		request := api.SubmitTasksRequest{Inputs: batch, ReleaseID: c.release, ParentTaskID: c.parent}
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

func (c caller) run(ctx context.Context, input api.TaskInput) (taskRef, jsontext.Value, error) {
	if ctx.Err() != nil {
		return taskRef{}, nil, cause(ctx)
	}
	report := newCallReport(ctx)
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
	var admitted taskRunEvent
	if err := events.next(&admitted); err != nil && !errors.Is(err, io.EOF) {
		return taskRef{}, nil, err
	}
	if admitted.Task == nil {
		return taskRef{}, nil, &FunctionOperationError{Message: "the run ended before it named the admitted task"}
	}
	task := taskRef{id: admitted.Task.ID, conn: c.conn}
	defer context.AfterFunc(ctx, stop)()
	view, value, err := task.follow(ctx, events, report)
	if err != nil {
		if ctx.Err() != nil {
			err = cause(ctx)
		}
		outcome, unconfirmed := string(TaskCancelled), c.cancel(ctx, []taskRef{task})
		if unconfirmed != nil {
			outcome = "cancellation not confirmed"
		}
		report.ended(task.id, outcome)
		return task, nil, errors.Join(err, unconfirmed)
	}
	report.ended(task.id, string(view.Status))
	if err := outcomeError(view); err != nil {
		return task, nil, err
	}
	if value == nil {
		value, err = task.storedValue(ctx)
	}
	return task, value, err
}

func (t taskRef) follow(ctx context.Context, events *lines, report *callReport) (TaskInfo, jsontext.Value, error) {
	defer t.watchQueued(ctx, report)()
	var printed int64
	for {
		var event taskRunEvent
		err := events.next(&event)
		if errors.Is(err, io.EOF) || (err != nil && isTransient(err) && ctx.Err() == nil) {
			break
		}
		if err != nil {
			return TaskInfo{}, nil, err
		}
		if event.Log != nil {
			printed = event.Log.ID
			if err := report.entry(*event.Log); err != nil {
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
		if err := report.entry(entry); err != nil {
			return TaskInfo{}, nil, err
		}
	}
	view, err := t.wait(ctx)
	return view, nil, err
}
