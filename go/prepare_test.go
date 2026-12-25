package lazycloud

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

func localAdd(application string) *Function[addInput, int] {
	app := NewApp(application)
	app.Package = "./cmd/" + application
	return app.Function("add", func(_ context.Context, in addInput) (int, error) { return in.A + in.B, nil })
}

// installCLI puts a lazycloud on the PATH that runs a shell script, and
// returns the file the script may count its runs in.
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
	runs := installCLI(t, `echo '{"release_id": "`+taskNumber(7).String()+`"}'; echo preparing >&2`)
	var output strings.Builder
	ctx := WithOutput(t.Context(), &output)
	function := localAdd("math")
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
	if err != nil || string(ran) != "prepare ./cmd/math:add --json|main\n" || output.String() != "preparing\n" {
		t.Fatalf("ran %q, printed %q, %v", ran, output.String(), err)
	}
	for _, asked := range platform.calls(addSubmit) {
		if request := read[api.SubmitTasksRequest](t, asked.body); request.ReleaseId == nil || *request.ReleaseId != taskNumber(7) {
			t.Fatalf("submitted %s", asked.body)
		}
	}
}

func TestAWorkingTreeThatCannotBePreparedSaysWhy(t *testing.T) {
	for name, test := range map[string]struct {
		install func(t *testing.T)
		forget  bool
		says    []string
	}{
		"without the CLI":     {install: func(t *testing.T) { t.Helper(); t.Setenv("PATH", t.TempDir()) }, says: []string{"uv tool install lazycloud-client", "Lookup"}},
		"when the CLI fails":  {install: func(t *testing.T) { t.Helper(); installCLI(t, "echo 'does not compile' >&2; exit 1") }, says: []string{"does not compile"}},
		"when it says little": {install: func(t *testing.T) { t.Helper(); installCLI(t, "echo '{}'") }, says: []string{"no release id"}},
		"without a package":   {install: func(t *testing.T) { t.Helper(); installCLI(t, "") }, forget: true, says: []string{"App.Package"}},
	} {
		t.Run(name, func(t *testing.T) {
			platform := newPlatform(t, nil)
			test.install(t)
			function := localAdd("math")
			if test.forget {
				function.app.Package = ""
			}
			_, err := function.Remote(WithOutput(t.Context(), &strings.Builder{}), addInput{})
			for _, says := range test.says {
				if err == nil || !strings.Contains(err.Error(), says) {
					t.Errorf("got %v, want %q", err, says)
				}
			}
			if sent := platform.calls(addRun); len(sent) != 0 {
				t.Errorf("ran %d times", len(sent))
			}
		})
	}
}

// recordPreview writes the record `lazycloud serve` keeps, where Python's
// json.dumps and hashlib put it.
func recordPreview(t *testing.T, platform *fakePlatform, kind, name, url string, expires float64) string {
	t.Helper()
	folder := filepath.Join(os.Getenv("LAZYCLOUD_HOME"), "serve-previews")
	path, err := previewRecord(platformAt(platform), "math", api.PreviewKind(kind), name)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]any{"preview_id": taskNumber(8), "url": url, "expires_at": expires})
	if err := errors.Join(err, os.MkdirAll(folder, 0o700), os.WriteFile(path, data, 0o600)); err != nil {
		t.Fatal(err)
	}
	return path
}

func platformAt(p *fakePlatform) platform { return platform{endpoint: p.URL, workspace: "main"} }

func TestAPreviewIsFoundWhereTheCLIRecordsIt(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("needs python3")
	}
	configure(t, nil)
	const script = `import hashlib, json
print(hashlib.sha256(json.dumps({"app": "math", "endpoint": "https://host.example", "kind": "function", "name": "add", "workspace": "main"}, sort_keys=True).encode()).hexdigest())`
	want, err := exec.CommandContext(t.Context(), python, "-c", script).Output()
	if err != nil {
		t.Fatal(err)
	}
	path, err := previewRecord(platform{endpoint: "https://host.example", workspace: "main"}, "math", api.PreviewKindFunction, "add")
	if err != nil || filepath.Base(path) != strings.TrimSpace(string(want))+".json" {
		t.Fatalf("got %s, %v, want %s", path, err, want)
	}
}

const never = 1e12

func TestRemoteRunsAPreviewWhileItIsUp(t *testing.T) {
	for name, test := range map[string]struct {
		state   route
		expires float64
		release int
	}{
		"up":      {state: replyJSON(map[string]any{"state": "ready"}), expires: never, release: 8},
		"stopped": {state: replyJSON(map[string]any{"state": "stopped"}), expires: never, release: 7},
		"gone":    {state: refuse(http.StatusNotFound, "not_found", "no preview"), expires: never, release: 7},
		"expired": {state: replyJSON(map[string]any{"state": "ready"}), expires: 1, release: 7},
	} {
		t.Run(name, func(t *testing.T) {
			platform := newPlatform(t, map[string]route{
				addSubmit:            replyJSON(map[string]any{"tasks": []any{task(1, TaskQueued)}}),
				"GET /previews/{id}": test.state,
			})
			installCLI(t, `echo '{"release_id": "`+taskNumber(7).String()+`"}'`)
			path := recordPreview(t, platform, "function", "add", "", test.expires)
			if _, err := localAdd("math").Spawn(t.Context(), addInput{}); err != nil {
				t.Fatal(err)
			}
			sent := read[api.SubmitTasksRequest](t, platform.calls(addSubmit)[0].body)
			if sent.ReleaseId == nil || *sent.ReleaseId != taskNumber(test.release) {
				t.Fatalf("ran release %v", sent.ReleaseId)
			}
			if _, err := os.Stat(path); (err == nil) != (test.release == 8) {
				t.Fatalf("the record is kept: %v", err)
			}
		})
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
		"not deployed":       {target: Target{Name: "other"}, refused: "deployment not found: math.other"},
	} {
		t.Run(name, func(t *testing.T) {
			platform := newPlatform(t, map[string]route{
				"GET /previews/{id}": replyJSON(map[string]any{"state": "ready"}),
				"GET /apps/math/workloads/endpoint/sum": replyJSON(map[string]any{
					"http":    map[string]any{"url": workload.URL + "/live", "version_url": workload.URL + "/v3"},
					"release": map[string]any{"spec": map[string]any{"authorized": test.authorized}},
				}),
			})
			if test.preview {
				recordPreview(t, platform, "endpoint", "sum", workload.URL+"/preview", never)
			}
			endpoint := NewApp("math").Endpoint("sum", func(_ context.Context, in addInput) (int, error) { return in.A + in.B, nil },
				EndpointOptions{Methods: []string{"get", "post"}, HTTPOptions: HTTPOptions{Authorized: &closed}})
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
