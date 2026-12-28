package api_test

import (
	"bufio"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

type sseEvent struct {
	id, event, data string
}

func (e *env) openStream(token, lastEventID string) (streamHead, <-chan sseEvent) {
	e.t.Helper()
	header := http.Header{}
	if lastEventID != "" {
		header.Set("Last-Event-ID", lastEventID)
	}
	resp, err := e.send("GET", "/v1/workspaces/acme/changes/stream", token, nil, header)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = resp.Body.Close() })
	head := streamHead{status: resp.StatusCode, contentType: resp.Header.Get("Content-Type")}
	events := make(chan sseEvent, 64)
	if resp.StatusCode != http.StatusOK {
		close(events)
		return head, events
	}
	go func() {
		defer close(events)
		scanner := bufio.NewScanner(resp.Body)
		var ev sseEvent
		for scanner.Scan() {
			line := scanner.Text()
			switch {
			case line == "":
				if ev.event != "" {
					events <- ev
				}
				ev = sseEvent{}
			case strings.HasPrefix(line, "id: "):
				ev.id = strings.TrimPrefix(line, "id: ")
			case strings.HasPrefix(line, "event: "):
				ev.event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				ev.data = strings.TrimPrefix(line, "data: ")
			}
		}
	}()
	return head, events
}

type streamHead struct {
	status      int
	contentType string
}

func (e *env) nextChange(events <-chan sseEvent, topic apitypes.ChangeTopic) (sseEvent, apitypes.ChangeEvent) {
	e.t.Helper()
	deadline := time.After(testkit.WaitLimit)
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				e.t.Fatal("the stream ended")
			}
			if ev.event != "change" {
				e.t.Fatalf("unexpected %s event: %s", ev.event, ev.data)
			}
			var change apitypes.ChangeEvent
			if err := json.Unmarshal([]byte(ev.data), &change); err != nil {
				e.t.Fatal(err)
			}
			for _, c := range change.Changes {
				if c.Topic == topic {
					return ev, change
				}
			}
		case <-deadline:
			e.t.Fatalf("no %s change", topic)
		}
	}
}

func TestChangeStreamOverHTTP(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if head, _ := e.openStream(e.outsider, ""); head.status != http.StatusForbidden {
		t.Fatalf("outsider stream: %d", head.status)
	}
	if head, _ := e.openStream(e.owner, "not-an-id"); head.status != http.StatusBadRequest {
		t.Fatalf("malformed Last-Event-ID: %d", head.status)
	}
	head, events := e.openStream(e.owner, "")
	if head.contentType != "text/event-stream" {
		t.Fatalf("content type %q", head.contentType)
	}
	e.deploy()
	e.nextChange(events, apitypes.ChangeTopicDeployments)

	fnPath := "/v1/workspaces/acme/apps/reports/workloads/function/summarize_sales/tasks"
	raw := json.RawMessage(`{"args": [], "kwargs": {}}`)
	submit := apitypes.SubmitTasksRequest{Inputs: []apitypes.TaskInput{{Value: raw}}}
	var first, second apitypes.SubmitTasksResponse
	if status := e.do("POST", fnPath, e.owner, submit, &first); status != 201 {
		t.Fatalf("submit: %d", status)
	}
	created, change := e.nextChange(events, apitypes.ChangeTopicTasks)
	if *change.Changes[0].TaskId != first.Tasks[0].Id || created.id == "" {
		t.Fatalf("task change %+v id %q", change, created.id)
	}
	if status := e.do("POST", fnPath, e.owner, submit, &second); status != 201 {
		t.Fatalf("submit: %d", status)
	}
	e.nextChange(events, apitypes.ChangeTopicTasks)

	_, resumed := e.openStream(e.owner, created.id)
	_, replayed := e.nextChange(resumed, apitypes.ChangeTopicTasks)
	if *replayed.Changes[0].TaskId != second.Tasks[0].Id {
		t.Fatalf("resumed with %+v, want the second task", replayed)
	}
	_, reset := e.openStream(e.owner, "999999999")
	select {
	case ev := <-reset:
		if ev.event != "reset" || !strings.Contains(ev.data, `"unknown_cursor"`) {
			t.Fatalf("stale cursor got %+v", ev)
		}
	case <-time.After(testkit.WaitLimit):
		t.Fatal("no reset for a stale cursor")
	}
}
