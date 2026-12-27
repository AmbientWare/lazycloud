package edge

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/execution"
)

// InvokeWait is how long an invocation holds the request for its result.
const InvokeWait = 60 * time.Second

// ErrInvalidArguments rejects a body or query that cannot become arguments.
var ErrInvalidArguments = errors.New("invalid request payload")

// InvocationArguments turns an HTTP body and query into a function's JSON
// arguments: the body's `args` and `kwargs` when present, else the whole body
// as keyword arguments, plus each query parameter as a keyword argument, a
// number when it is written as a JSON one and a list when it repeats.
func InvocationArguments(body []byte, query url.Values) ([]byte, error) {
	args := []json.RawMessage{}
	kwargs := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(body)) > 0 {
		var payload map[string]json.RawMessage
		if err := json.Unmarshal(body, &payload); err != nil {
			var other any
			if json.Unmarshal(body, &other) == nil {
				return nil, fmt.Errorf("%w: request payload must be a JSON object", ErrInvalidArguments)
			}
			return nil, ErrInvalidArguments
		}
		delete(payload, "result_format")
		if raw, ok := payload["args"]; ok {
			delete(payload, "args")
			var list []json.RawMessage
			if json.Unmarshal(raw, &list) == nil && list != nil {
				args = list
			}
		}
		raw, hasKwargs := payload["kwargs"]
		delete(payload, "kwargs")
		var object map[string]json.RawMessage
		switch {
		case hasKwargs && json.Unmarshal(raw, &object) == nil && object != nil:
			kwargs = object
		case len(payload) > 0:
			kwargs = payload
		}
	}
	keys := make([]string, 0, len(query))
	for key := range query {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		values := query[key]
		if len(values) == 1 {
			kwargs[key] = queryValue(values[0])
			continue
		}
		list := make([]json.RawMessage, len(values))
		for n, v := range values {
			list[n] = queryValue(v)
		}
		encoded, err := json.Marshal(list)
		if err != nil {
			return nil, fmt.Errorf("encode query list: %w", err)
		}
		kwargs[key] = encoded
	}
	out, err := json.Marshal(map[string]any{"args": args, "kwargs": kwargs})
	if err != nil {
		return nil, fmt.Errorf("encode arguments: %w", err)
	}
	return out, nil
}

// QueryArguments reads a query as the runners do, leaving no pair out: only &
// separates pairs, and a % that starts no escape is text.
func QueryArguments(raw string) url.Values {
	values := url.Values{}
	for pair := range strings.SplitSeq(raw, "&") {
		if pair != "" {
			name, value, _ := strings.Cut(pair, "=")
			name = queryText(name)
			values[name] = append(values[name], queryText(value))
		}
	}
	return values
}

func queryText(raw string) string {
	raw = strings.ReplaceAll(raw, "+", " ")
	text := make([]byte, 0, len(raw))
	for n := 0; n < len(raw); n++ {
		if raw[n] == '%' && n+2 < len(raw) {
			if escaped, err := hex.DecodeString(raw[n+1 : n+3]); err == nil {
				text = append(text, escaped...)
				n += 2
				continue
			}
		}
		text = append(text, raw[n])
	}
	return strings.ToValidUTF8(string(text), "\ufffd")
}

func queryValue(value string) json.RawMessage {
	number := []byte(strings.TrimSpace(value))
	if json.Valid(number) && (number[0] == '-' || '0' <= number[0] && number[0] <= '9') {
		return number
	}
	encoded, _ := json.Marshal(value) // a string always encodes
	return encoded
}

// Invoke admits one JSON task against a function, on release when it is
// set, and waits up to wait for it. A succeeded task carries its JSON
// result, returned beside the invocation; it is nil when the invocation
// carries none.
func Invoke(ctx context.Context, exec *execution.Execution, listener *database.Listener, req execution.SubmitRequest, arguments []byte, wait time.Duration) (apitypes.Invocation, *execution.Result, error) {
	req.Inputs = []execution.TaskInput{{Arguments: arguments}}
	tasks, err := exec.Submit(ctx, req)
	if err != nil {
		return apitypes.Invocation{}, nil, err
	}
	task, err := exec.GetTask(ctx, listener, req.Workspace, tasks[0].ID, wait)
	if err != nil {
		return apitypes.Invocation{}, nil, err
	}
	out := apitypes.Invocation{Task: execution.APITask(task)}
	if task.Status != execution.TaskSucceeded {
		return out, nil, nil
	}
	result, err := exec.TaskResult(ctx, req.Workspace, task.ID)
	if err != nil {
		return apitypes.Invocation{}, nil, err
	}
	out.Result = &result.Value
	return out, &result, nil
}

func (e *Edge) invoke(w http.ResponseWriter, r *http.Request, t target) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		apitypes.WriteError(w, http.StatusMethodNotAllowed, apitypes.InvalidRequest, "a function is invoked with POST")
		return
	}
	body, err := readWhole(r.Body, execution.MaxPayloadBytes)
	if err != nil {
		e.fail(w, r, err)
		return
	}
	arguments, err := InvocationArguments(body, QueryArguments(r.URL.RawQuery))
	if err != nil {
		apitypes.WriteError(w, http.StatusBadRequest, apitypes.InvalidRequest, err.Error())
		return
	}
	out, _, err := Invoke(r.Context(), e.execution, e.listener, execution.SubmitRequest{
		Workspace: t.workload.workspace, App: t.workload.app, Function: t.workload.name, Release: &t.release.id,
	}, arguments, InvokeWait)
	var refused *apitypes.Error
	switch {
	case errors.As(err, &refused) && (refused.Code == apitypes.TooManyPendingTasks || refused.Code == apitypes.Conflict):
		apitypes.WriteJSON(w, refused.Code.HTTPStatus(), refused)
		return
	case errors.Is(err, execution.ErrNotFound):
		apitypes.WriteError(w, http.StatusNotFound, apitypes.NotFound, "the function is not deployed")
		return
	case errors.Is(err, execution.ErrPayloadTooLarge):
		e.fail(w, r, errBodyTooLarge)
		return
	case err != nil:
		e.fail(w, r, err)
		return
	}
	w.Header().Set("X-Task-Id", out.Task.Id.String())
	w.Header().Add("Access-Control-Expose-Headers", "X-Task-Id")
	apitypes.WriteJSON(w, http.StatusOK, out)
}
