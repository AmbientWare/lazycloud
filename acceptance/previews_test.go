//go:build hostruntime

package acceptance

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

const previewApp = `
import lazycloud

app = lazycloud.App("demo")


@app.function(name="add")
def add(a: int, b: int) -> int:
    return a + b
`

// A function preview takes the function's tasks submitted to it and HTTP
// invocations, and stops once no follower renews its lease.
func TestFunctionPreviewTakesTasksAndLapsesWithoutAFollower(t *testing.T) {
	t.Parallel()
	p := startPlatform(t)
	source := p.upload(map[string]string{"app.py": previewApp})
	var preview apitypes.Preview
	if status := p.apiCall(http.MethodPost, "/v1/workspaces/ws/apps/demo/previews", apitypes.PreviewRequest{Spec: spec("add", "app:add", source, nil)}, &preview); status != http.StatusCreated {
		t.Fatalf("create preview: %d", status)
	}
	input := apitypes.TaskInput{Value: json.RawMessage(`{"args": [2, 3], "kwargs": {}}`)}
	var submitted apitypes.SubmitTasksResponse
	request := apitypes.SubmitTasksRequest{Inputs: []apitypes.TaskInput{input}, ReleaseId: &preview.Id}
	if status := p.apiCall(http.MethodPost, "/v1/workspaces/ws/apps/demo/workloads/function/add/tasks", request, &submitted); status != http.StatusCreated {
		t.Fatalf("submit to the preview: %d", status)
	}
	task := p.finished(submitted.Tasks[0].Id.String())
	if task.Status != apitypes.TaskStatusSucceeded || task.ReleaseId != preview.Id {
		t.Fatalf("preview task: %+v", task)
	}
	status, _, body := p.call(http.MethodPost, preview.Url, `{"a": 20, "b": 22}`)
	if status != http.StatusOK || !strings.Contains(body, `"result":42`) {
		t.Fatalf("invoke the preview over HTTP: %d %s", status, body)
	}

	if _, err := p.pool.Exec(t.Context(), `update previews set lease_expires_at = now() - interval '1 second' where release_id = $1`, preview.Id); err != nil {
		t.Fatal(err)
	}
	testkit.Eventually(t, "the lapsed preview to stop its container", func() bool { return liveContainers(t, p.pool, preview.Id) == 0 })
}
