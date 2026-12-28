package lazycloud

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

func localAdd() *Function[addInput, int] {
	app := NewApp("math")
	app.File = "cmd/math/main.go"
	return app.Function("add", func(_ context.Context, in addInput) (int, error) { return in.A + in.B, nil }, FunctionOptions{})
}

func installCLI(t *testing.T, script string) string {
	t.Helper()
	folder := t.TempDir()
	runs := filepath.Join(folder, "runs")
	body := "#!/bin/sh\necho \"$*|$LAZYCLOUD_WORKSPACE\" >> '" + runs + "'\n" + script + "\n"
	if err := os.WriteFile(filepath.Join(folder, "lazycloud"), []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", folder)
	return runs
}

func TestRemoteRunsTheWorkingTreePreparedOnce(t *testing.T) {
	platform := newPlatform(t, map[string]route{addSubmit: replyJSON(map[string]any{"tasks": []any{task(1, TaskQueued)}})})
	runs := installCLI(t, `echo '{"release_id": "`+taskNumber(7)+`"}'; echo preparing >&2`)
	var output strings.Builder
	ctx := WithRemoteOutput(t.Context(), &output)
	function := localAdd()
	var callers sync.WaitGroup
	for range 4 {
		callers.Go(func() {
			if _, err := function.Spawn(ctx, addInput{}); err != nil {
				t.Error(err)
			}
		})
	}
	callers.Wait()
	ran, err := os.ReadFile(runs)
	if err != nil || string(ran) != "prepare cmd/math/main.go:math.function.add --json|main\n" || output.String() != "preparing\n" {
		t.Fatalf("ran %q, printed %q, %v", ran, output.String(), err)
	}
	for _, asked := range platform.calls(addSubmit) {
		if request := read[api.SubmitTasksRequest](t, asked.body); request.ReleaseID == nil || *request.ReleaseID != taskNumber(7) {
			t.Fatalf("submitted %s", asked.body)
		}
	}
}

func TestAWorkingTreeThatCannotBePreparedSaysWhy(t *testing.T) {
	for name, test := range map[string]struct {
		install func(t *testing.T)
		says    string
	}{
		"without the CLI":    {install: func(t *testing.T) { t.Helper(); t.Setenv("PATH", t.TempDir()) }, says: "uv tool install lazycloud-client"},
		"when the CLI fails": {install: func(t *testing.T) { t.Helper(); installCLI(t, "echo 'does not compile' >&2; exit 1") }, says: "does not compile"},
	} {
		t.Run(name, func(t *testing.T) {
			platform := newPlatform(t, nil)
			test.install(t)
			_, err := localAdd().Remote(WithRemoteOutput(t.Context(), &strings.Builder{}), addInput{})
			if err == nil || !strings.Contains(err.Error(), test.says) {
				t.Errorf("got %v, want %q", err, test.says)
			}
			if sent := platform.calls(addRun); len(sent) != 0 {
				t.Errorf("ran %d times", len(sent))
			}
		})
	}
}

func recordPreview(t *testing.T, platform *fakePlatform, kind, name, url string, expires float64) string {
	t.Helper()
	folder := filepath.Join(os.Getenv("LAZYCLOUD_HOME"), "serve-previews")
	digest := sha256.Sum256([]byte(strings.Join([]string{platform.URL, "main", "math", kind, name}, "\n")))
	path := filepath.Join(folder, hex.EncodeToString(digest[:])+".json")
	data, err := json.Marshal(map[string]any{"preview_id": taskNumber(8), "url": url, "expires_at": expires})
	if err := errors.Join(err, os.MkdirAll(folder, 0o700), os.WriteFile(path, data, 0o600)); err != nil {
		t.Fatal(err)
	}
	return path
}

const never = 1e12

func TestACallRunsTheWorkingTreeOnceItsPreviewEnded(t *testing.T) {
	for name, test := range map[string]struct {
		state   route
		expires float64
	}{
		"stopped": {state: replyJSON(map[string]any{"state": "stopped"}), expires: never},
		"gone":    {state: refuse(http.StatusNotFound, "not_found", "no preview"), expires: never},
		"expired": {state: replyJSON(map[string]any{"state": "ready"}), expires: 1},
	} {
		t.Run(name, func(t *testing.T) {
			platform := newPlatform(t, map[string]route{
				addSubmit:            replyJSON(map[string]any{"tasks": []any{task(1, TaskQueued)}}),
				"GET /previews/{id}": test.state,
			})
			installCLI(t, `echo '{"release_id": "`+taskNumber(7)+`"}'`)
			path := recordPreview(t, platform, "function", "add", "", test.expires)
			if _, err := localAdd().Spawn(t.Context(), addInput{}); err != nil {
				t.Fatal(err)
			}
			sent := read[api.SubmitTasksRequest](t, platform.calls(addSubmit)[0].body)
			if sent.ReleaseID == nil || *sent.ReleaseID != taskNumber(7) {
				t.Fatalf("ran release %v", sent.ReleaseID)
			}
			if _, err := os.Stat(path); err == nil {
				t.Fatal("the ended preview's record is kept")
			}
		})
	}
}

func TestACallOfADeployedEndpointEndsAtItsTimeout(t *testing.T) {
	workload := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("["))
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(workload.Close)
	newPlatform(t, map[string]route{"GET /apps/math/workloads/endpoint/{name}": replyJSON(map[string]any{
		"http": map[string]any{"url": workload.URL}, "release": map[string]any{"spec": map[string]any{}},
	})})
	endpoint := DeployedEndpoint[None, None]{App: DeployedApp{Name: "math"}, Name: "slow", Timeout: 100 * time.Millisecond}
	ctx, end := context.WithCancel(t.Context())
	t.Cleanup(end)
	if answer, err := endpoint.Request(ctx, None{}); !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "within 100ms") {
		t.Errorf("got %+v, %v", answer, err)
	}
}

func TestARequestCarriesTheTokenOnlyWhereItIsAskedFor(t *testing.T) {
	var auth, method, target string
	workload := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth, method, target = r.Header.Get("Authorization"), r.Method, r.URL.String()
		w.WriteHeader(http.StatusTeapot)
		_, _ = w.Write([]byte(`{"a":1,"b":2}`))
	}))
	t.Cleanup(workload.Close)
	const bearer = "Bearer " + testToken
	closed := false
	for name, test := range map[string]struct {
		authorized any
		preview    bool
		target     Target
		auth, path string
		refused    string
	}{
		"private deployment": {authorized: true, auth: bearer, path: "/live"},
		"by default":         {auth: bearer, path: "/live"},
		"public deployment":  {authorized: false, path: "/live"},
		"a version":          {authorized: true, preview: true, target: Target{Version: 3}, auth: bearer, path: "/v3"},
		"public preview":     {authorized: true, preview: true, path: "/preview"},
		"past the preview":   {authorized: true, preview: true, target: Target{Via: ViaDeployed}, auth: bearer, path: "/live"},
		"no preview":         {target: Target{Via: ViaPreview}, refused: "no preview"},
		"another deployment": {authorized: true, preview: true, target: Target{Name: "total"}, auth: bearer, path: "/total"},
		"not deployed":       {target: Target{Name: "other"}, refused: "workload not found: math.other"},
	} {
		t.Run(name, func(t *testing.T) {
			platform := newPlatform(t, map[string]route{
				"GET /previews/{id}":                      replyJSON(map[string]any{"state": "ready"}),
				"GET /apps/math/workloads/endpoint/total": replyJSON(map[string]any{"http": map[string]any{"url": workload.URL + "/total"}}),
				"GET /apps/math/workloads/endpoint/sum": replyJSON(map[string]any{
					"http":    map[string]any{"url": workload.URL + "/live", "version_url": workload.URL + "/v3"},
					"release": map[string]any{"spec": map[string]any{"authorized": test.authorized}},
				}),
			})
			if test.preview {
				recordPreview(t, platform, "endpoint", "sum", workload.URL+"/preview", never)
			}
			endpoint := NewApp("math").Endpoint("sum", func(_ context.Context, in addInput) (int, error) { return in.A + in.B, nil },
				EndpointOptions{Methods: []string{"get", "post"}, Authorized: &closed})
			got, err := endpoint.Request(t.Context(), addInput{A: 1}, test.target)
			if test.refused != "" {
				if err == nil || !strings.Contains(err.Error(), test.refused) {
					t.Fatalf("got %v, want %q", err, test.refused)
				}
				return
			}
			var body addInput
			if err != nil || got.StatusCode != http.StatusTeapot || got.JSON(&body) != nil || body.B != 2 {
				t.Fatalf("got %+v, %v", got, err)
			}
			if target != test.path || method != http.MethodPost || auth != test.auth {
				t.Fatalf("asked %s %s with %q", method, target, auth)
			}
		})
	}
}

func TestAnAnswersTimeMayBeNullOrHaveNoOffset(t *testing.T) {
	t.Parallel()
	var read struct{ Null, Local time.Time }
	err := (&Response{Body: []byte(`{"Null": null, "Local": "2026-01-02T03:04:05"}`)}).JSON(&read)
	if err != nil || !read.Null.IsZero() || !read.Local.Equal(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)) {
		t.Fatalf("read %+v, %v", read, err)
	}
}
