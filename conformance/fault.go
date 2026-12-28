package conformance

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
)

var taskID = regexp.MustCompile(`"id":"([0-9a-f-]{36})"`)

type faultyAPI struct {
	Fault

	endpoint   string
	operations *Operations
	interrupt  context.CancelFunc

	mu        sync.Mutex
	calls     map[string]int
	submitted bytes.Buffer
}

func (f Fault) between(t *testing.T, api Client, interrupt context.CancelFunc) *faultyAPI {
	t.Helper()
	operations, err := NewOperations()
	if err != nil {
		t.Fatal(err)
	}
	target, err := url.Parse(api.Endpoint)
	if err != nil {
		t.Fatal(err)
	}
	faulty := &faultyAPI{Fault: f, operations: operations, interrupt: interrupt, calls: map[string]int{}}
	server := httptest.NewServer(&httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(target)
			switch operation := operations.of(r.In); {
			case operation == "":
			case operation == f.Paged:
				query := r.Out.URL.Query()
				query.Set("limit", "1")
				r.Out.URL.RawQuery = query.Encode()
			case operation == f.Interrupted && !submits(operation):
				interrupt()
			}
		},
		ModifyResponse: faulty.answer,
		ErrorHandler:   func(http.ResponseWriter, *http.Request, error) { panic(http.ErrAbortHandler) },
	})
	t.Cleanup(server.Close)
	faulty.endpoint = server.URL
	return faulty
}

// submits reports whether an operation admits tasks, which an interrupted
// program can cancel only once it knows the answer.
func submits(operation string) bool { return operation == "submitTasks" || operation == "runTask" }

func (f *faultyAPI) answer(resp *http.Response) error {
	operation := f.operations.of(resp.Request)
	f.mu.Lock()
	f.calls[operation]++
	first := f.calls[operation] == 1
	f.mu.Unlock()
	if submits(operation) {
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.TeeReader(resp.Body, f), resp.Body}
	}
	switch {
	case operation == "":
	case first && operation == f.Failed:
		return fail(resp)
	case first && operation == f.Lost:
		return http.ErrAbortHandler
	case operation == f.Lost && !f.operations.reads(operation):
		// The program would wait for tasks that nothing runs.
		return fail(resp)
	case operation == f.Interrupted && submits(operation):
		f.interrupt()
	}
	return nil
}

func fail(resp *http.Response) error {
	if err := resp.Body.Close(); err != nil {
		return fmt.Errorf("drop an answer: %w", err)
	}
	body := `{"code": "internal", "message": "the row's fault"}`
	resp.StatusCode, resp.Status = http.StatusInternalServerError, ""
	resp.Body, resp.ContentLength = io.NopCloser(strings.NewReader(body)), int64(len(body))
	resp.Header = http.Header{"Content-Type": {"application/json"}}
	return nil
}

func (f *faultyAPI) Write(data []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.submitted.Write(data)
	return len(data), nil
}

func (f *faultyAPI) check(t *testing.T, api Client) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if calls := f.calls[f.Paged]; f.Paged != "" && calls < 2 {
		t.Errorf("%s was asked for %d pages of one item; want every page", f.Paged, calls)
	}
	if calls := f.calls[f.Failed]; f.Failed != "" && calls < 2 {
		t.Errorf("%s, which failed once, was called %d times; want the next call to ask again", f.Failed, calls)
	}
	if f.Lost != "" {
		calls, read := f.calls[f.Lost], f.operations.reads(f.Lost)
		if read && calls < 2 || !read && calls != 1 {
			t.Errorf("%s, whose first answer was lost, was called %d times; want a read again and a change once", f.Lost, calls)
		}
	}
	if f.Interrupted == "" {
		return
	}
	submitted := taskID.FindAllSubmatch(f.submitted.Bytes(), -1)
	if len(submitted) == 0 {
		t.Error("the program was interrupted before it submitted a task")
	}
	for _, id := range submitted {
		var task apitypes.Task
		if api.Get(t, "tasks/"+string(id[1]), &task); task.Status != apitypes.TaskStatusCancelled {
			t.Errorf("the interrupted program left its task %s", task.Status)
		}
	}
}
