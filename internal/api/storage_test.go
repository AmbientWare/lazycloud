package api_test

import (
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
)

// TestSchemaPatternsCompile guards against patterns Go's regexp rejects,
// such as repeat counts above 1000, which only fail when a request uses them.
func TestSchemaPatternsCompile(t *testing.T) {
	t.Parallel()
	for name, schema := range document.Components.Schemas {
		if p := schema.Value.Pattern; p != "" {
			if _, err := regexp.Compile(p); err != nil {
				t.Errorf("schema %s: %v", name, err)
			}
		}
	}
}

func TestStorageRoutes(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ws := "/v1/workspaces/acme"
	var failure apitypes.Error

	if status := e.do("POST", ws+"/queues/jobs%2Fnightly/messages", e.owner, apitypes.PutQueueMessagesRequest{Messages: [][]byte{[]byte(`"a"`), []byte(`"b"`)}}, nil); status != http.StatusNoContent {
		t.Fatalf("put: %d", status)
	}
	var popped apitypes.QueueMessageResult
	if status := e.do("POST", ws+"/queues/jobs%2Fnightly/pop", e.owner, nil, &popped); status != http.StatusOK || popped.Message == nil || string(*popped.Message) != `"a"` {
		t.Fatalf("pop: %d %+v", status, popped)
	}
	var queues apitypes.QueuePage
	if status := e.do("GET", ws+"/queues", e.owner, nil, &queues); status != http.StatusOK || len(queues.Queues) != 1 || queues.Queues[0].Name != "jobs/nightly" || queues.Queues[0].Size != 1 {
		t.Fatalf("queues: %d %+v", status, queues)
	}
	var empty map[string]any
	if status := e.do("POST", ws+"/queues/never/pop", e.owner, nil, &empty); status != http.StatusOK || len(empty) != 0 {
		t.Fatalf("pop of an empty queue: %d %v", status, empty)
	}

	key := ws + "/maps/cache/entries/" + strings.ReplaceAll("user/42", "/", "%2F")
	var written apitypes.MapEntryWrite
	if status := e.do("PUT", key, e.owner, apitypes.SetMapEntryRequest{Value: []byte(`{"n":1}`)}, &written); status != http.StatusOK {
		t.Fatalf("set: %d", status)
	}
	var entry apitypes.MapEntry
	if status := e.do("GET", key, e.owner, nil, &entry); status != http.StatusOK || entry.Key != "user/42" || entry.Revision != written.Revision {
		t.Fatalf("get: %d %+v", status, entry)
	}
	stale := "999999"
	if status := e.do("PUT", key, e.owner, apitypes.SetMapEntryRequest{Value: []byte(`2`), IfRevision: &stale}, &failure); status != http.StatusConflict || failure.Code != apitypes.Conflict {
		t.Fatalf("stale write: %d %+v", status, failure)
	}
}

func TestSecretWritesHonorTheirPrecondition(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	put := func(precondition string) int {
		header := http.Header{}
		if precondition != "" {
			header.Set(precondition, "*")
		}
		resp, err := e.send("PUT", "/v1/workspaces/acme/secrets/API_KEY", e.owner, apitypes.SecretValueUpdate{Value: "v"}, header)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	for _, step := range []struct {
		precondition string
		want         int
	}{{"If-Match", 404}, {"If-None-Match", 200}, {"If-None-Match", 409}, {"If-Match", 200}, {"", 200}} {
		if got := put(step.precondition); got != step.want {
			t.Fatalf("PUT with %q: %d, want %d", step.precondition, got, step.want)
		}
	}
}
