package lazycloud

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

type addInput struct {
	A int `json:"a"`
	B int `json:"b"`
}

func add() *Function[addInput, int] { return Lookup[addInput, int]("math", "add") }

const (
	addRun    = "POST /apps/math/workloads/function/add/run"
	addSubmit = "POST /apps/math/workloads/function/add/tasks"
)

func task(n int, status TaskStatus) map[string]any {
	view := map[string]any{"id": taskNumber(n), "app": "math", "function": "add", "status": status}
	if status == TaskFailed {
		view["failure"] = map[string]any{"kind": "user_error", "type": "ValueError", "message": "bad input", "traceback": "at add"}
	}
	return view
}

func logLine(id int, text string) map[string]any {
	return map[string]any{"log": map[string]any{"id": id, "data": text, "stream": "stdout"}}
}

// events answers with a stream of lines, then ends it as after says.
func events(after func(http.ResponseWriter, *http.Request), lines ...any) route {
	return func(w http.ResponseWriter, r *http.Request) {
		for _, line := range lines {
			_ = json.NewEncoder(w).Encode(line)
			_, _ = w.Write([]byte("\n")) // A heartbeat.
		}
		_ = http.NewResponseController(w).Flush()
		if after != nil {
			after(w, r)
		}
	}
}

func finishedRun(n int, value any) map[string]any {
	return map[string]any{"task": task(n, TaskSucceeded), "result": map[string]any{"value": value}}
}

func stopped(platform *fakePlatform) []uuid.UUID {
	var ids []uuid.UUID
	for _, asked := range platform.calls("POST /tasks/stop") {
		var request api.StopTasksRequest
		_ = json.Unmarshal(asked.body, &request)
		ids = append(ids, request.TaskIds...)
	}
	return ids
}

var stopAnswer = replyJSON(map[string]any{"stopped": []string{}, "skipped": []string{}})

func TestRemotePrintsTheCallsOutputAndReturnsItsValue(t *testing.T) {
	stored := replyJSON(map[string]any{"value": 3})
	for name, routes := range map[string]map[string]route{
		"in one stream": {
			addRun: events(nil, map[string]any{"task": task(1, TaskQueued)}, logLine(1, "one\n"), logLine(2, "two"), finishedRun(1, 3)),
		},
		"after the stream was lost": {
			addRun: events(drop, map[string]any{"task": task(1, TaskQueued)}, logLine(1, "one\n")),
			"GET /tasks/{id}/logs": inTurn(drop, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("after") != "1" || r.URL.Query().Get("follow") != "true" {
					refuse(http.StatusBadRequest, "invalid_request", r.URL.RawQuery)(w, r)
					return
				}
				events(nil, logLine(2, "two")["log"])(w, r)
			}),
			"GET /tasks/{id}":        inTurn(refuse(http.StatusServiceUnavailable, "unavailable", "starting"), replyJSON(task(1, TaskRunning)), replyJSON(task(1, TaskSucceeded))),
			"GET /tasks/{id}/result": stored,
		},
		"with a value too large for the stream": {
			addRun:                   events(nil, map[string]any{"task": task(1, TaskQueued)}, logLine(1, "one\n"), logLine(2, "two"), map[string]any{"task": task(1, TaskSucceeded)}),
			"GET /tasks/{id}/result": stored,
		},
	} {
		t.Run(name, func(t *testing.T) {
			platform := newPlatform(t, routes)
			var output bytes.Buffer
			sum, err := add().Remote(WithOutput(t.Context(), &output), addInput{A: 1, B: 2})
			if err != nil || sum != 3 || output.String() != "one\ntwo\n" {
				t.Fatalf("got %d, %v, output %q", sum, err, output.String())
			}
			runs := platform.calls(addRun)
			if len(runs) != 1 || string(read[api.RunTaskRequest](t, runs[0].body).Input.Value) != `{"args":[],"kwargs":{"a":1,"b":2}}` {
				t.Fatalf("ran %d times: %s", len(runs), runs[0].body)
			}
			if ids := stopped(platform); ids != nil {
				t.Fatalf("a finished call was cancelled: %v", ids)
			}
		})
	}
}

func TestWhatACallPrintsGoesToStandardErrorOnlyOutsideAContainer(t *testing.T) {
	standard := os.Stderr
	t.Cleanup(func() { os.Stderr = standard })
	for container, want := range map[string]string{"": "printed\n", "c": ""} {
		newPlatform(t, map[string]route{addRun: events(nil, map[string]any{"task": task(1, TaskQueued)}, logLine(1, "printed"), finishedRun(1, 3))})
		t.Setenv("CONTAINER_ID", container)
		path := filepath.Join(t.TempDir(), "stderr")
		file, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		os.Stderr = file
		_, err = add().Remote(t.Context(), addInput{})
		os.Stderr = standard
		printed, unread := os.ReadFile(path)
		if err := errors.Join(err, unread, file.Close()); err != nil || string(printed) != want {
			t.Errorf("in container %q it printed %q, %v", container, printed, err)
		}
	}
}

func TestACallThatFailsHasATypedError(t *testing.T) {
	for name, test := range map[string]struct {
		run  route
		want any
		says string
	}{
		"the handler's error": {
			run:  events(nil, map[string]any{"task": task(1, TaskQueued)}, map[string]any{"task": task(1, TaskFailed)}),
			want: new(*RemoteTaskError), says: "ValueError: bad input\n\nRemote traceback:\nat add",
		},
		"cancelled": {
			run:  events(nil, map[string]any{"task": task(1, TaskQueued)}, map[string]any{"task": task(1, TaskCancelled)}),
			want: new(*TaskCancelledError), says: "was cancelled",
		},
		"not deployed":          {run: refuse(http.StatusNotFound, "not_found", "no function"), want: new(*FunctionNotDeployedError), says: "math.add"},
		"another type's result": {run: events(nil, map[string]any{"task": task(1, TaskQueued)}, finishedRun(1, "three")), want: new(*FunctionOperationError), says: "does not fit"},
		"no task":               {run: events(nil), want: new(*FunctionOperationError), says: "before it named"},
	} {
		t.Run(name, func(t *testing.T) {
			newPlatform(t, map[string]route{addRun: test.run})
			_, err := add().Remote(t.Context(), addInput{})
			if !errors.As(err, test.want) || !strings.Contains(err.Error(), test.says) {
				t.Fatalf("got %T %v, want %T saying %q", err, err, test.want, test.says)
			}
		})
	}
}

func TestASubmissionWithoutAnAnswerIsNeverSentAgain(t *testing.T) {
	for name, lost := range map[string]route{"a dropped connection": drop, "a gateway's error": refuse(http.StatusBadGateway, "unavailable", "gone")} {
		for operation, submit := range map[string]func(context.Context) error{
			addRun:    func(ctx context.Context) error { _, err := add().Remote(ctx, addInput{}); return err },
			addSubmit: func(ctx context.Context) error { _, err := add().Spawn(ctx, addInput{}); return err },
		} {
			t.Run(operation+" "+name, func(t *testing.T) {
				platform := newPlatform(t, map[string]route{operation: lost})
				if err := submit(t.Context()); err == nil {
					t.Fatal("a lost submission succeeded")
				}
				if sent := len(platform.calls(operation)); sent != 1 {
					t.Fatalf("sent %d times", sent)
				}
			})
		}
	}
}

func TestEndingTheContextCancelsWhatWasAdmitted(t *testing.T) {
	admit := func(n int) route {
		return func(w http.ResponseWriter, r *http.Request) {
			var request api.SubmitTasksRequest
			_ = json.NewDecoder(r.Body).Decode(&request)
			views := make([]any, len(request.Inputs))
			for i := range views {
				views[i] = task(n+i, TaskQueued)
			}
			replyJSON(map[string]any{"tasks": views})(w, r)
		}
	}
	// ending ends the call's context, then answers.
	ending := func(end func(), next route) route {
		return func(w http.ResponseWriter, r *http.Request) { end(); next(w, r) }
	}
	hold := func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
	for name, test := range map[string]struct {
		routes func(end func()) map[string]route
		call   func(context.Context) error
		want   []int
	}{
		"while a call is admitted": {
			routes: func(end func()) map[string]route {
				return map[string]route{addRun: ending(end, events(hold, map[string]any{"task": task(1, TaskQueued)}))}
			},
			call: func(ctx context.Context) error { _, err := add().Remote(ctx, addInput{}); return err },
			want: []int{1},
		},
		"while a call is followed": {
			routes: func(end func()) map[string]route {
				return map[string]route{addRun: events(func(w http.ResponseWriter, r *http.Request) { end(); hold(w, r) }, map[string]any{"task": task(1, TaskRunning)})}
			},
			call: func(ctx context.Context) error { _, err := add().Remote(ctx, addInput{}); return err },
			want: []int{1},
		},
		"while calls are submitted": {
			routes: func(end func()) map[string]route { return map[string]route{addSubmit: ending(end, admit(1))} },
			call: func(ctx context.Context) error {
				_, err := add().SpawnMap(ctx, make([]addInput, maxTaskBatch+1))
				return err
			},
			want: numbers(1, maxTaskBatch),
		},
		"while a map is waited for": {
			routes: func(end func()) map[string]route {
				first := map[string]any{"task": task(1, TaskSucceeded), "result": map[string]any{"value": 1}}
				return map[string]route{
					addSubmit:          admit(1),
					"POST /tasks/wait": inTurn(replyJSON(map[string]any{"tasks": []any{first}, "missing_task_ids": []string{}}), ending(end, hold)),
				}
			},
			call: func(ctx context.Context) error {
				var last error
				for _, err := range add().Map(ctx, make([]addInput, 3)) {
					last = err
				}
				return last
			},
			want: []int{2, 3},
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, end := context.WithCancel(t.Context())
			defer end()
			routes := test.routes(end)
			// Cancelling is worth asking twice for.
			routes["POST /tasks/stop"] = inTurn(drop, stopAnswer)
			platform := newPlatform(t, routes)
			if err := test.call(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("got %v, want the context's end", err)
			}
			want := make([]uuid.UUID, len(test.want))
			for i, n := range test.want {
				want[i] = taskNumber(n)
			}
			ids := stopped(platform)
			if len(ids) != 2*len(want) || !slices.Equal(ids[len(want):], want) {
				t.Fatalf("cancelled %v, want %v twice", ids, want)
			}
		})
	}
}

func numbers(from, to int) []int {
	var list []int
	for n := from; n <= to; n++ {
		list = append(list, n)
	}
	return list
}

func TestACancellationThatCannotBeConfirmedIsReported(t *testing.T) {
	newPlatform(t, map[string]route{
		addRun:             events(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("not json\n")) }, map[string]any{"task": task(1, TaskRunning)}),
		"POST /tasks/stop": refuse(http.StatusForbidden, "forbidden", "read only"),
	})
	_, err := add().Remote(t.Context(), addInput{})
	var refused *APIError
	if !errors.As(err, &refused) || !strings.Contains(err.Error(), "could not be confirmed") || !strings.Contains(err.Error(), "cannot read") {
		t.Fatalf("got %v", err)
	}
}

func TestInputsAreSubmittedInOrderedBatches(t *testing.T) {
	const inputs = 2*maxTaskBatch + 500
	admit := func(w http.ResponseWriter, r *http.Request) {
		var request api.SubmitTasksRequest
		_ = json.NewDecoder(r.Body).Decode(&request)
		views := make([]any, len(request.Inputs))
		for i, input := range request.Inputs {
			var value struct {
				Kwargs addInput `json:"kwargs"`
			}
			_ = json.Unmarshal(input.Value, &value)
			views[i] = task(value.Kwargs.A, TaskQueued)
		}
		replyJSON(map[string]any{"tasks": views})(w, r)
	}
	given := make([]addInput, inputs)
	for n := range given {
		given[n].A = n
	}
	for name, test := range map[string]struct {
		submit    route
		submitted int
	}{
		"all of them":             {submit: admit, submitted: inputs},
		"until one batch is lost": {submit: inTurn(admit, admit, drop), submitted: 2 * maxTaskBatch},
	} {
		t.Run(name, func(t *testing.T) {
			platform := newPlatform(t, map[string]route{addSubmit: test.submit})
			calls, err := add().SpawnMap(t.Context(), given)
			var ids []string
			for _, call := range calls {
				ids = append(ids, call.ID())
			}
			var partial *MapSubmissionError
			if errors.As(err, &partial) {
				for _, task := range partial.Submitted {
					ids = append(ids, task.ID())
				}
			}
			if (test.submitted == inputs) != (err == nil) || len(ids) != test.submitted || len(platform.calls(addSubmit)) != 3 {
				t.Fatalf("%d tasks from %d requests, %v", len(ids), len(platform.calls(addSubmit)), err)
			}
			for n, id := range ids {
				if id != taskNumber(n).String() {
					t.Fatalf("task %d is %s", n, id)
				}
			}
		})
	}
}

// finishing answers waits with every task asked about: odd ones failed, task
// 4's value is left out and task 6 is unknown.
func finishing(w http.ResponseWriter, r *http.Request) {
	var request api.WaitTasksRequest
	_ = json.NewDecoder(r.Body).Decode(&request)
	tasks, missing := []any{}, []uuid.UUID{}
	for n := range 8 {
		switch {
		case !slices.Contains(request.TaskIds, taskNumber(n)):
		case n == 6:
			missing = append(missing, taskNumber(n))
		case n%2 == 1:
			tasks = append(tasks, map[string]any{"task": task(n, TaskFailed)})
		case n == 4:
			tasks = append(tasks, map[string]any{"task": task(n, TaskSucceeded), "result_omitted": true})
		default:
			tasks = append(tasks, map[string]any{"task": task(n, TaskSucceeded), "result": map[string]any{"value": n * 10}})
		}
	}
	slices.Reverse(tasks)
	replyJSON(map[string]any{"tasks": tasks, "missing_task_ids": missing})(w, r)
}

func TestResultsComeInTheOrderOfTheirCalls(t *testing.T) {
	platform := newPlatform(t, map[string]route{
		"POST /tasks/wait":       inTurn(drop, finishing),
		"GET /tasks/{id}/result": replyJSON(map[string]any{"value": 40}),
		addSubmit:                replyJSON(map[string]any{"tasks": []any{task(2, TaskQueued), task(3, TaskQueued), task(0, TaskQueued)}}),
	})
	var calls []*Call[int]
	for _, n := range []int{4, 2, 3, 2, 6, 0} {
		task, err := TaskFromID(t.Context(), taskNumber(n).String())
		if err != nil {
			t.Fatal(err)
		}
		calls = append(calls, &Call[int]{ref: task.ref})
	}
	values, err := Gather(t.Context(), calls...)
	if want := []int{40, 20, 0, 20, 0, 0}; !slices.Equal(values, want) {
		t.Fatalf("got %v, want %v", values, want)
	}
	var failed *RemoteTaskError
	var missing *TaskNotFoundError
	if !errors.As(err, &failed) || failed.TaskID != taskNumber(3).String() || !errors.As(err, &missing) || missing.TaskID != taskNumber(6).String() {
		t.Fatalf("got %v, want the failures of tasks 3 and 6", err)
	}

	var mapped []string
	for value, err := range add().Map(t.Context(), make([]addInput, 3)) {
		mapped = append(mapped, fmt.Sprint(value, errors.As(err, &failed)))
	}
	if want := []string{"20 false", "0 true", "0 false"}; !slices.Equal(mapped, want) {
		t.Fatalf("got %v, want %v", mapped, want)
	}
	if ids := stopped(platform); ids != nil {
		t.Fatalf("cancelled %v", ids)
	}
}

func TestACallAsAnArgumentIsADependency(t *testing.T) {
	platform := newPlatform(t, map[string]route{addSubmit: replyJSON(map[string]any{"tasks": []any{task(9, TaskQueued)}})})
	other := func(t *testing.T, workspace string) *Task {
		t.Helper()
		found, err := TaskFromID(WithWorkspace(t.Context(), workspace), taskNumber(1).String())
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	first := other(t, "main")
	if _, err := add().SpawnArgs(t.Context(), Args{"a": first, "b": []any{first, *first, 2}}); err != nil {
		t.Fatal(err)
	}
	reference := `{"$task":"` + taskNumber(1).String() + `"}`
	input := read[api.SubmitTasksRequest](t, platform.calls(addSubmit)[0].body).Inputs[0]
	value := read[struct{ Kwargs map[string]json.RawMessage }](t, input.Value)
	if string(value.Kwargs["a"]) != reference || string(value.Kwargs["b"]) != "["+reference+","+reference+",2]" {
		t.Fatalf("sent %s", input.Value)
	}
	if input.DependsOn == nil || !slices.Equal(*input.DependsOn, []uuid.UUID{taskNumber(1)}) {
		t.Fatalf("depends on %v", input.DependsOn)
	}
	for name, arguments := range map[string]Args{
		"another workspace's call": {"a": other(t, "elsewhere")},
		"a value without JSON":     {"a": func() {}},
	} {
		if _, err := add().SpawnArgs(t.Context(), arguments); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if sent := len(platform.calls(addSubmit)); sent != 1 {
		t.Fatalf("submitted %d times", sent)
	}
}

func TestAHandlersCallsAreItsTasksChildren(t *testing.T) {
	platform := newPlatform(t, map[string]route{addSubmit: replyJSON(map[string]any{"tasks": []any{task(2, TaskQueued)}})})
	t.Setenv("CONTAINER_ID", "c")
	local := NewApp("math").Function("add", func(_ context.Context, in addInput) (int, error) { return in.A + in.B, nil })
	if _, err := local.Spawn(inTask(t.Context(), taskNumber(1)), addInput{}); err != nil {
		t.Fatal(err)
	}
	request := read[api.SubmitTasksRequest](t, platform.calls(addSubmit)[0].body)
	if request.ParentTaskID == nil || *request.ParentTaskID != taskNumber(1) || request.ReleaseID != nil {
		t.Fatalf("sent %s", platform.calls(addSubmit)[0].body)
	}
}

func TestNothingIsCalledWhileAProgramDescribesItsApps(t *testing.T) {
	platform := newPlatform(t, map[string]route{addSubmit: replyJSON(map[string]any{"tasks": []any{task(2, TaskQueued)}})})
	t.Setenv("LAZYCLOUD_DESCRIBE", "/dev/null")
	if _, err := add().Spawn(t.Context(), addInput{}); err == nil || len(platform.calls(addSubmit)) != 0 {
		t.Fatalf("got %v", err)
	}
}

func TestProgressTellsWhyATaskIsStillQueued(t *testing.T) {
	queued := func(reason PendingReason) map[string]any {
		view := task(1, TaskQueued)
		view["pending"] = map[string]any{"reason": reason, "message": "waiting"}
		return view
	}
	newPlatform(t, map[string]route{
		"GET /tasks/{id}":        inTurn(replyJSON(queued(PendingQueued)), replyJSON(queued(PendingQueued)), replyJSON(queued(PendingStartingContainer)), replyJSON(task(1, TaskSucceeded))),
		"GET /tasks/{id}/result": replyJSON(map[string]any{"value": 1}),
	})
	var reasons []PendingReason
	ctx := WithProgress(t.Context(), func(p PendingProgress) { reasons = append(reasons, p.Reason) })
	call, err := TaskFromID(ctx, taskNumber(1).String())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := call.Get(ctx); err != nil {
		t.Fatal(err)
	}
	if want := []PendingReason{PendingQueued, PendingStartingContainer, ""}; !slices.Equal(reasons, want) {
		t.Fatalf("got %q, want %q", reasons, want)
	}
}
