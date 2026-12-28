package lazycloud

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

type addInput struct {
	A int `json:"a"`
	B int `json:"b"`
}

func add() DeployedFunction[addInput, int] { return Lookup[addInput, int]("math", "add") }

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

func events(after func(http.ResponseWriter, *http.Request), lines ...any) route {
	return func(w http.ResponseWriter, r *http.Request) {
		for _, line := range lines {
			_ = json.NewEncoder(w).Encode(line)
			_, _ = w.Write([]byte("\n"))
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

func stopped(platform *fakePlatform) []string {
	var ids []string
	for _, asked := range platform.calls("POST /tasks/cancel") {
		var request api.CancelTasksRequest
		_ = json.Unmarshal(asked.body, &request)
		ids = append(ids, request.TaskIds...)
	}
	return ids
}

func TestRemotePrintsTheCallsOutputAndReturnsItsValue(t *testing.T) {
	stored := replyJSON(map[string]any{"value": 3})
	for name, routes := range map[string]map[string]route{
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
			sum, err := add().Remote(WithRemoteOutput(t.Context(), &output), addInput{A: 1, B: 2})
			printed, ended, _ := strings.Cut(output.String(), "✓")
			if err != nil || sum != 3 || printed != "one\ntwo\n" || !strings.Contains(ended, taskNumber(1)+" succeeded") {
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

func TestAResultOfAnotherTypeIsAnError(t *testing.T) {
	newPlatform(t, map[string]route{addRun: events(nil, map[string]any{"task": task(1, TaskQueued)}, finishedRun(1, "three"))})
	_, err := add().Remote(t.Context(), addInput{})
	if _, ok := errors.AsType[*FunctionOperationError](err); !ok {
		t.Fatalf("got %T %v", err, err)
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
				if id != taskNumber(n) {
					t.Fatalf("task %d is %s", n, id)
				}
			}
		})
	}
}

func finishing(w http.ResponseWriter, r *http.Request) {
	var request api.WaitTasksRequest
	_ = json.NewDecoder(r.Body).Decode(&request)
	tasks, missing := []any{}, []string{}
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
		task, err := TaskFromID(t.Context(), taskNumber(n))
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
	if !errors.As(err, &failed) || failed.TaskID != taskNumber(3) || !errors.As(err, &missing) || missing.TaskID != taskNumber(6) {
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

func TestMapStopsTakingResultsWhileItsFirstTaskLags(t *testing.T) {
	const inputs = 800
	// The largest result and the most results the platform answers with inline.
	value, most := strings.Repeat("x", 255<<10), 16
	taken, takenWhileFirstLagged := 0, 0
	newPlatform(t, map[string]route{
		addSubmit: func(w http.ResponseWriter, r *http.Request) {
			views := make([]any, inputs)
			for n := range views {
				views[n] = task(n, TaskQueued)
			}
			replyJSON(map[string]any{"tasks": views})(w, r)
		},
		"POST /tasks/wait": func(w http.ResponseWriter, r *http.Request) {
			var request api.WaitTasksRequest
			_ = json.NewDecoder(r.Body).Decode(&request)
			var finished []string
			for _, id := range request.TaskIds {
				if id != taskNumber(0) && len(finished) < most {
					finished = append(finished, `{"task":{"id":"`+id+`","status":"succeeded"},"result":{"value":"`+value+`"}}`)
				}
			}
			taken += len(finished)
			if finished == nil {
				takenWhileFirstLagged = taken
				finished = []string{`{"task":{"id":"` + taskNumber(0) + `","status":"succeeded"},"result":{"value":1}}`}
			}
			_, _ = io.WriteString(w, `{"tasks":[`+strings.Join(finished, ",")+`],"missing_task_ids":[]}`)
		},
	})
	for first, err := range add().Map(t.Context(), make([]addInput, inputs)) {
		if err != nil || first != 1 {
			t.Fatalf("got %d, %v", first, err)
		}
		break
	}
	if takenWhileFirstLagged == 0 || takenWhileFirstLagged == inputs-1 {
		t.Fatalf("took %d results before the first task's", takenWhileFirstLagged)
	}
}

func TestNothingIsCalledWhileAProgramDescribesItsApps(t *testing.T) {
	platform := newPlatform(t, map[string]route{addSubmit: replyJSON(map[string]any{"tasks": []any{task(2, TaskQueued)}})})
	t.Setenv("LAZYCLOUD_DESCRIBE", "/dev/null")
	if _, err := add().Spawn(t.Context(), addInput{}); err == nil || len(platform.calls(addSubmit)) != 0 {
		t.Fatalf("got %v", err)
	}
}

func TestAHandlerTakesThePositionsACallOfItsTypeSends(t *testing.T) {
	type total struct {
		Label   string `json:"label,omitempty"`
		Start   int    `json:"start" args:"position"`
		Amounts []int  `json:"amounts" args:"rest"`
	}
	sent, err := encodeArguments(total{Label: "sum", Start: 1, Amounts: []int{2, 3}})
	if err != nil {
		t.Fatal(err)
	}
	arguments, err := readArguments(sent)
	if err != nil {
		t.Fatal(err)
	}
	got, err := callOf(func(_ context.Context, in total) (total, error) { return in, nil })(t.Context(), arguments)
	if want := (total{Label: "sum", Start: 1, Amounts: []int{2, 3}}); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, %v, want %+v", got, err, want)
	}
}

func TestArgumentsAreSentByNameOrByPosition(t *testing.T) {
	type total struct {
		Start   int    `json:"start,omitzero" args:"position"`
		Amounts []int  `json:"amounts,omitempty" args:"rest"`
		Label   string `json:"label,omitempty"`
	}
	const submit = "POST /apps/math/workloads/function/total/tasks"
	for name, test := range map[string]struct {
		spawn func(ctx context.Context) error
		want  string
	}{
		"a struct's tagged fields": {
			spawn: func(ctx context.Context) error {
				_, err := Lookup[total, int]("math", "total").Spawn(ctx, total{Start: 1, Amounts: []int{2, 3}, Label: "sum"})
				return err
			}, want: `{"args":[1,2,3],"kwargs":{"label":"sum"}}`,
		},
		"a Positional": {
			spawn: func(ctx context.Context) error {
				_, err := Lookup[Positional, int]("math", "total").Spawn(ctx, Positional{1, "two"})
				return err
			}, want: `{"args":[1,"two"],"kwargs":{}}`,
		},
		"names": {
			spawn: func(ctx context.Context) error {
				_, err := Lookup[Args, int]("math", "total").Spawn(ctx, Args{"label": "sum"})
				return err
			}, want: `{"args":[],"kwargs":{"label":"sum"}}`,
		},
		"a position after one left out": {spawn: func(ctx context.Context) error {
			_, err := Lookup[total, int]("math", "total").Spawn(ctx, total{Amounts: []int{2}})
			return err
		}},
		"neither": {spawn: func(ctx context.Context) error {
			_, err := Lookup[int, int]("math", "total").Spawn(ctx, 3)
			return err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			platform := newPlatform(t, map[string]route{submit: replyJSON(map[string]any{"tasks": []any{task(1, TaskQueued)}})})
			err := test.spawn(t.Context())
			sent := platform.calls(submit)
			if test.want == "" {
				if err == nil || len(sent) != 0 {
					t.Fatalf("got %v after %d requests", err, len(sent))
				}
				return
			}
			if err != nil || string(read[api.SubmitTasksRequest](t, sent[0].body).Inputs[0].Value) != test.want {
				t.Fatalf("got %v, sent %s, want %s", err, sent[0].body, test.want)
			}
		})
	}
}
