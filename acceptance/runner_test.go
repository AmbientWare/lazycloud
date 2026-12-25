//go:build hostruntime

package acceptance

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func goRunner(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gorunner")
	if err := testkit.GoBuild(t.Context(), path, "./gorunner"); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func (p *platform) imageWithoutPython() string {
	p.t.Helper()
	ctx := p.t.Context()
	base, err := name.ParseReference(pythonBase(), name.Insecure)
	if err != nil {
		p.t.Fatal(err)
	}
	img, err := remote.Image(base, remote.WithContext(ctx))
	if err != nil {
		p.t.Fatal(err)
	}
	digest, err := img.Digest()
	if err != nil {
		p.t.Fatal(err)
	}
	reference := p.images.FilesystemRepository(p.workspace.ID) + "@" + digest.String()
	published, err := name.ParseReference(reference, name.Insecure)
	if err != nil {
		p.t.Fatal(err)
	}
	if err := remote.Write(published, img, remote.WithContext(ctx)); err != nil {
		p.t.Fatal(err)
	}
	id, err := p.images.RegisterFilesystem(ctx, p.workspace.ID, reference, runtime.GOARCH, nil)
	if err != nil {
		p.t.Fatal(err)
	}
	var image apitypes.Image
	testkit.Eventually(p.t, "the image without Python to be ready", func() bool {
		if status := p.apiCall(http.MethodGet, "/v1/workspaces/ws/images/"+id, nil, &image); status != http.StatusOK {
			p.t.Fatalf("read the image: %d", status)
		}
		return image.Ready
	})
	if image.PythonVersion != nil {
		p.t.Fatalf("the image has Python %s", *image.PythonVersion)
	}
	return id
}

func TestAGoWorkloadServesCallsSchedulesRequestsAndAWebApp(t *testing.T) {
	t.Parallel()
	p := startPlatform(t)
	image := p.imageWithoutPython()
	source := p.upload(map[string]string{".lazycloud/app": goRunner(t)})
	goWorkload := func(s apitypes.WorkloadSpec) apitypes.WorkloadSpec {
		s.Image = apitypes.ImageSpec{ImageId: &image}
		s.Runtime = new(apitypes.Go)
		return s
	}
	add := goWorkload(spec("add", "add", source, nil))
	add.Cron = new("@yearly")
	workloads := apitypes.DeploymentRequest{Workloads: []apitypes.WorkloadSpec{
		add,
		goWorkload(endpointSpec(source, "greet", "greet", "/")),
		goWorkload(spec("site", "site", source, &apitypes.HttpSpec{Kind: apitypes.HttpKindWeb})),
	}}
	if status := p.apiCall(http.MethodPost, "/v1/workspaces/ws/apps/plain/deployments", workloads, nil); status != http.StatusOK {
		t.Fatalf("deploy: %d", status)
	}

	submit := func(input apitypes.TaskInput) uuid.UUID {
		t.Helper()
		var submitted apitypes.SubmitTasksResponse
		request := apitypes.SubmitTasksRequest{Inputs: []apitypes.TaskInput{input}}
		if status := p.apiCall(http.MethodPost, "/v1/workspaces/ws/apps/plain/workloads/function/add/tasks", request, &submitted); status != http.StatusCreated {
			t.Fatalf("submit: %d", status)
		}
		return submitted.Tasks[0].Id
	}
	first := submit(apitypes.TaskInput{Value: json.RawMessage(`{"kwargs": {"a": 20, "b": 21}}`)})
	id := submit(apitypes.TaskInput{
		Value:     json.RawMessage(`{"kwargs": {"a": {"$task": "` + first.String() + `"}, "b": 1}}`),
		DependsOn: &[]uuid.UUID{first},
	}).String()
	if task := p.finished(id); task.Status != apitypes.TaskStatusSucceeded {
		t.Fatalf("the call: %+v %+v", task, task.Failure)
	}
	var result apitypes.Payload
	if status := p.apiCall(http.MethodGet, "/v1/workspaces/ws/tasks/"+id+"/result", nil, &result); status != http.StatusOK || string(result.Value) != "42" {
		t.Fatalf("the call's result: %d %+v; want 42", status, result)
	}

	if _, err := p.pool.Exec(t.Context(), "update schedules set next_fire_at = now()"); err != nil {
		t.Fatal(err)
	}
	if err := p.schedules.Fire(t.Context(), slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	var scheduled string
	if err := p.pool.QueryRow(t.Context(), "select id::text from tasks where scheduled_for is not null").Scan(&scheduled); err != nil {
		t.Fatal(err)
	}
	if task := p.finished(scheduled); task.Status != apitypes.TaskStatusSucceeded {
		t.Fatalf("the scheduled run: %+v %+v", task, task.Failure)
	}

	status, _, body := p.call(http.MethodGet, p.describe("plain", apitypes.WorkloadKindEndpoint, "greet").Url, "")
	if status != http.StatusOK || body != "hello from go, python runtime mounted: false" {
		t.Fatalf("the request: %d %s", status, body)
	}

	site := p.describe("plain", apitypes.WorkloadKindWeb, "site").Url
	if status, _, body := p.call(http.MethodGet, site+"/about", ""); status != http.StatusOK || body != "about this go app" {
		t.Fatalf("the web app's page: %d %s", status, body)
	}
	socket := p.dialWebSocket(site+"/echo", p.token)
	defer socket.close()
	socket.send("hi")
	if got := socket.receive(); got != "go:hi" {
		t.Fatalf("the web app's WebSocket answered %q", got)
	}
}
