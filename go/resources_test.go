package lazycloud

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

func container() map[string]any {
	return map[string]any{"id": taskNumber(1), "release_id": taskNumber(7), "state": "ready"}
}

// runningSandbox is a sandbox that is ready, and the platform it runs on.
func runningSandbox(t *testing.T, routes map[string]route) (*SandboxInstance, *fakePlatform) {
	t.Helper()
	routes["POST /containers/{id}/connect"] = replyJSON(container())
	platform := newPlatform(t, routes)
	sandbox, err := ConnectSandbox(t.Context(), taskNumber(1).String())
	if err != nil {
		t.Fatal(err)
	}
	return sandbox, platform
}

func TestASandboxNobodyReceivesIsStopped(t *testing.T) {
	stop := "POST /containers/" + taskNumber(1).String() + "/stop"
	starting := refuse(http.StatusServiceUnavailable, "unavailable", "still starting")
	for name, test := range map[string]struct {
		connect func(end func()) route
		port    route
		created bool
		want    error
	}{
		"ready": {connect: func(func()) route { return inTurn(starting, replyJSON(container())) }, port: replyJSON(map[string]any{"port": 80, "url": "u"}), created: true},
		"it stopped": {
			connect: func(func()) route { return refuse(http.StatusConflict, "conflict", "it exited") },
			want:    &APIError{StatusCode: 409, Code: CodeConflict, Message: "it exited"},
		},
		"the port is refused": {
			connect: func(func()) route { return replyJSON(container()) }, port: refuse(http.StatusBadRequest, "invalid_request", "port 80"),
			want: &APIError{StatusCode: 400, Code: CodeInvalidRequest, Message: "port 80"},
		},
		"the context ends": {connect: func(end func()) route {
			return func(_ http.ResponseWriter, r *http.Request) { end(); <-r.Context().Done() }
		}, want: context.Canceled},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, end := context.WithCancel(t.Context())
			defer end()
			if test.port == nil {
				test.port = drop
			}
			platform := newPlatform(t, map[string]route{
				"POST /instances":               replyJSON(container()),
				"POST /containers/{id}/connect": test.connect(end),
				"POST /containers/{id}/ports":   test.port,
				"POST /containers/{id}/stop":    replyJSON(container()),
			})
			sandbox, err := NewApp("math").Sandbox("box", SandboxOptions{Ports: []int{80}}).CreateFromSnapshot(ctx, taskNumber(3).String())
			if (sandbox != nil) != test.created || (len(platform.calls(stop)) == 0) != test.created {
				t.Fatalf("got %v, %v and %d stops", sandbox, err, len(platform.calls(stop)))
			}
			var failed *SandboxConnectionError
			if !test.created && (!errors.As(err, &failed) || failed.Cleanup != nil || !strings.Contains(err.Error(), test.want.Error())) {
				t.Fatalf("got %v, want %v", err, test.want)
			}
		})
	}
}

func process(running bool, stdout string) route {
	view := map[string]any{"pid": 12, "process_id": "p", "running": running, "stdout": stdout}
	if !running {
		view["exit_code"] = 3
	}
	return replyJSON(view)
}

func TestASandboxCommandIsStartedOnceAndKilledWithItsContext(t *testing.T) {
	const processes = "POST /containers/{id}/processes"
	asked := strings.ReplaceAll(processes, "{id}", taskNumber(1).String())
	t.Run("it runs", func(t *testing.T) {
		sandbox, platform := runningSandbox(t, map[string]route{
			processes:                              process(true, ""),
			"GET /containers/{id}/processes/{pid}": inTurn(drop, process(true, "o"), process(false, "out")),
		})
		ended, err := sandbox.Run(t.Context(), SandboxCommand{Args: []string{"make", "all"}})
		if err != nil || ended.ExitCode == nil || *ended.ExitCode != 3 || ended.Stdout != "out" {
			t.Fatalf("got %+v, %v", ended, err)
		}
		if request := read[api.ProcessRequest](t, platform.calls(asked)[0].body); !slices.Equal(request.Args, []string{"make", "all"}) || *request.Cwd != "/workspace" {
			t.Fatalf("started %+v", request)
		}
	})
	t.Run("its start had no answer", func(t *testing.T) {
		sandbox, platform := runningSandbox(t, map[string]route{processes: drop})
		_, err := sandbox.Run(t.Context(), SandboxCommand{Args: []string{"make"}})
		var failed *SandboxProcessError
		if !errors.As(err, &failed) || len(platform.calls(asked)) != 1 {
			t.Fatalf("got %v after %d starts", err, len(platform.calls(asked)))
		}
	})
	t.Run("its context ends", func(t *testing.T) {
		ctx, end := context.WithCancel(t.Context())
		defer end()
		sandbox, platform := runningSandbox(t, map[string]route{
			processes: process(true, ""),
			"GET /containers/{id}/processes/{pid}": inTurn(
				func(_ http.ResponseWriter, r *http.Request) { end(); <-r.Context().Done() }, process(false, "")),
			"POST /containers/{id}/processes/{pid}/kill": done,
		})
		_, err := sandbox.Run(ctx, SandboxCommand{Args: []string{"make"}})
		if !errors.Is(err, context.Canceled) || len(platform.calls(asked+"/p/kill")) != 1 {
			t.Fatalf("got %v after %d kills", err, len(platform.calls(asked+"/p/kill")))
		}
	})
}

func TestASandboxProcessesOutputArrivesInWholeLines(t *testing.T) {
	sandbox, _ := runningSandbox(t, map[string]route{
		"POST /containers/{id}/processes":      process(true, ""),
		"GET /containers/{id}/processes/{pid}": inTurn(process(true, "one\ntw"), process(false, "one\ntwo\nend")),
	})
	started, err := sandbox.Start(t.Context(), SandboxCommand{Args: []string{"make"}})
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for line, err := range started.Stdout(t.Context()) {
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, line)
	}
	if want := []string{"one\n", "two\n", "end"}; !slices.Equal(lines, want) {
		t.Fatalf("got %q, want %q", lines, want)
	}
}

func TestSandboxFilesAreCopiedAndNeverListedInPart(t *testing.T) {
	var written []byte
	sandbox, platform := runningSandbox(t, map[string]route{
		"PUT /containers/{id}/files/content": func(w http.ResponseWriter, r *http.Request) { written, _ = io.ReadAll(r.Body); done(w, r) },
		"GET /containers/{id}/files/content": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(written) },
		"GET /containers/{id}/files":         replyJSON(map[string]any{"files": []any{map[string]any{"name": "a"}}, "truncated": true}),
	})
	folder := t.TempDir()
	from, to := filepath.Join(folder, "from"), filepath.Join(folder, "new", "to")
	if err := os.WriteFile(from, []byte("text"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(sandbox.Files.Upload(t.Context(), from, "/data/a b"), sandbox.Files.Download(t.Context(), "/data/a b", to)); err != nil {
		t.Fatal(err)
	}
	if copied, err := os.ReadFile(to); err != nil || string(copied) != "text" {
		t.Fatalf("copied %q, %v", copied, err)
	}
	if put := platform.calls("PUT /containers/" + taskNumber(1).String() + "/files/content")[0].path; !strings.HasSuffix(put, "?mode=420&path=%2Fdata%2Fa+b") {
		t.Fatalf("wrote %s", put)
	}
	var failed *SandboxFileError
	if _, err := sandbox.Files.List(t.Context(), "/data"); !errors.As(err, &failed) {
		t.Fatalf("a cut listing gave %v", err)
	}
}

func TestAContainerPreparesASandboxItself(t *testing.T) {
	var source []byte
	store := objectStore(t, func(_ http.ResponseWriter, r *http.Request) { source, _ = io.ReadAll(r.Body) })
	database := map[string]any{"id": taskNumber(4), "name": "main", "engine": "postgres", "status": map[string]any{"phase": "ready"}}
	platform := newPlatform(t, map[string]route{
		"GET /databases":                replyJSON(map[string]any{"databases": []any{}}),
		"GET /databases/options":        replyJSON(map[string]any{"available": true}),
		"POST /databases":               replyJSON(database),
		"POST /images":                  replyJSON(map[string]any{"image": map[string]any{"id": "img", "ready": false, "python_version": "3.12.4"}, "build": map[string]any{"id": taskNumber(6), "status": "building"}}),
		"GET /image-builds/{id}/logs":   events(nil, map[string]any{"id": 1, "data": "step 1"}),
		"GET /image-builds/{id}":        replyJSON(map[string]any{"id": taskNumber(6), "status": "succeeded"}),
		"POST /sources":                 inTurn(replyJSON(map[string]any{"present": false, "upload": map[string]any{"url": store.URL, "headers": map[string]string{"X-Digest": "d"}}}), replyJSON(map[string]any{"present": true})),
		"POST /apps/math/releases":      replyJSON(map[string]any{"id": taskNumber(7)}),
		"POST /instances":               replyJSON(container()),
		"POST /containers/{id}/connect": replyJSON(container()),
		"GET /machines":                 replyJSON(map[string]any{"machines": []any{}}),
	})
	t.Setenv("CONTAINER_ID", "c")
	var output strings.Builder
	ctx := WithOutput(t.Context(), &output)
	box := NewApp("math").Sandbox("box", SandboxOptions{Environment: Environment{Image: &Image{Base: "debian"}, Databases: []DatabaseUse{Postgres{Name: "main"}}}})
	for range 2 {
		if sandbox, err := box.Create(ctx); err != nil || sandbox.ID != taskNumber(1).String() || sandbox.ReleaseID != taskNumber(7).String() {
			t.Fatalf("got %+v, %v", sandbox, err)
		}
	}
	releases := platform.calls("POST /apps/math/releases")
	spec := read[api.WorkloadSpec](t, releases[0].body)
	stored := read[api.SourceUploadRequest](t, platform.calls("POST /sources")[0].body)
	if len(releases) != 1 || *spec.Image.ImageID != "img" || *spec.Image.PythonVersion != "3.12" || spec.Source.Sha256 != stored.Sha256 || int64(len(source)) != stored.SizeBytes {
		t.Fatalf("prepared %d times: %s", len(releases), releases[0].body)
	}
	if len(platform.calls("POST /databases")) != 1 || output.String() != "step 1\n" {
		t.Fatalf("created %d databases, printed %q", len(platform.calls("POST /databases")), output.String())
	}
}

func TestADevboxIsRefusedBeforeItIsPrepared(t *testing.T) {
	for name, id := range map[string]string{"on a laptop": "", "in a container": "c"} {
		t.Run(name, func(t *testing.T) {
			platform := newPlatform(t, nil)
			t.Setenv("CONTAINER_ID", id)
			_, err := NewApp("math").Devbox("box", DevboxOptions{RootDisk: "20Gi"}).Run(t.Context())
			if err == nil || !strings.Contains(err.Error(), "Resume") || len(platform.asked) != 0 {
				t.Fatalf("got %v after %+v", err, platform.asked)
			}
		})
	}
}

func TestAnImageThatDoesNotBuildSaysWhy(t *testing.T) {
	image := map[string]any{"id": "img", "ready": false}
	for name, routes := range map[string]map[string]route{
		"a refused definition": {"POST /images": refuse(http.StatusBadRequest, "invalid_request", "bad base")},
		"a failed build": {
			"POST /images":                replyJSON(map[string]any{"image": image, "build": map[string]any{"id": taskNumber(6), "status": "building"}}),
			"GET /image-builds/{id}/logs": events(nil),
			"GET /image-builds/{id}":      replyJSON(map[string]any{"id": taskNumber(6), "status": "failed", "failure": "bad base"}),
		},
	} {
		t.Run(name, func(t *testing.T) {
			newPlatform(t, routes)
			_, err := (&Image{Base: "x"}).Build(t.Context())
			var failed *ImageBuildError
			if !errors.As(err, &failed) || failed.Reason != "bad base" {
				t.Fatalf("got %v", err)
			}
		})
	}
}

func TestADatabaseIsCreatedOnceAndWaitedFor(t *testing.T) {
	database := func(engine, phase string) map[string]any {
		return map[string]any{"id": taskNumber(4), "name": "main", "engine": engine, "status": map[string]any{"phase": phase}}
	}
	listed := func(found ...any) route { return replyJSON(map[string]any{"databases": found}) }
	for name, test := range map[string]struct {
		routes  map[string]route
		created int
		want    any
	}{
		"missing":      {routes: map[string]route{"GET /databases": listed()}, created: 1},
		"there":        {routes: map[string]route{"GET /databases": listed(database("postgres", "ready"))}},
		"other engine": {routes: map[string]route{"GET /databases": listed(database("valkey", "ready"))}, want: new(error)},
		"not allowed": {
			routes: map[string]route{
				"GET /databases": listed(), "GET /databases/options": replyJSON(map[string]any{"available": false, "unavailable_message": "no fleet"}),
			}, want: new(*DatabaseUnavailableError),
		},
	} {
		t.Run(name, func(t *testing.T) {
			routes := map[string]route{"GET /databases/options": replyJSON(map[string]any{"available": true}), "POST /databases": replyJSON(database("postgres", "creating"))}
			for call, answer := range test.routes {
				routes[call] = answer
			}
			platform := newPlatform(t, routes)
			_, err := Postgres{Name: "main"}.Manage().Create(t.Context())
			if test.want == nil && err != nil || test.want != nil && !errors.As(err, test.want) {
				t.Fatalf("got %v", err)
			}
			if made := len(platform.calls("POST /databases")); made != test.created {
				t.Fatalf("created %d", made)
			}
		})
	}
	newPlatform(t, map[string]route{"GET /databases": listed(database("postgres", "failed"))})
	var broken *DatabaseNotReadyError
	if _, err := (Postgres{Name: "main"}).Manage().Wait(t.Context()); !errors.As(err, &broken) {
		t.Fatalf("a failed database gave %v", err)
	}
	newPlatform(t, map[string]route{"GET /databases": listed()})
	var missing *DatabaseNotFoundError
	if _, err := (Postgres{Name: "main"}).Manage().Stop(t.Context()); !errors.As(err, &missing) {
		t.Fatalf("a missing database gave %v", err)
	}
}

func TestAWorkloadReadsTheDatabasesItLists(t *testing.T) {
	configure(t, nil)
	t.Setenv("LAZYCLOUD_DB_MAIN_URL", "postgres://main")
	t.Setenv("LAZYCLOUD_DB_MAIN_PASSWORD", "p")
	t.Setenv("LAZYCLOUD_DB_MAIN_RO_URL", "postgres://main-ro")
	t.Setenv("LAZYCLOUD_DB_MAIN__REPORTS_URL", "postgres://reports")
	t.Setenv("LAZYCLOUD_DB_MAIN__REPORTS_RO_URL", "postgres://reports-ro")
	pair := Postgres{Name: "main", HighAvailability: true}
	reports := pair.Credential("reports", ReadOnly)
	for want, got := range map[string]string{
		"LAZYCLOUD_DB_MAIN_URL": pair.URLSecret(), "LAZYCLOUD_DB_MAIN_PASSWORD": pair.PasswordSecret(), "LAZYCLOUD_DB_MAIN_RO_URL": pair.ReadURLSecret(),
		"LAZYCLOUD_DB_MAIN__REPORTS_URL": reports.URLSecret(), "LAZYCLOUD_DB_MAIN__REPORTS_RO_URL": reports.ReadURLSecret(),
		"LAZYCLOUD_DB_MY_CACHE_URL": Valkey{Name: "my-cache"}.URLSecret(),
	} {
		if got != want {
			t.Errorf("a secret is named %s, want %s", got, want)
		}
	}
	for want, get := range map[string]func() (string, error){
		"postgres://main": pair.URL, "p": pair.Password, "postgres://main-ro": pair.ReadURL,
		"postgres://reports": reports.URL, "postgres://reports-ro": reports.ReadURL,
	} {
		if value, err := get(); err != nil || value != want {
			t.Errorf("got %q, %v, want %q", value, err, want)
		}
	}
	var unlisted *DatabaseNotListedError
	if _, err := (Valkey{Name: "other"}).URL(); !errors.As(err, &unlisted) || unlisted.Secret != "LAZYCLOUD_DB_OTHER_URL" {
		t.Errorf("a database that is not listed gave %v", err)
	}
	if _, err := (Postgres{Name: "main"}).ReadURL(); err == nil {
		t.Error("a single database gave a read address")
	}
}

func TestADeploymentIsFoundByNameVersionOrID(t *testing.T) {
	workload := func(app, name string) map[string]any {
		return map[string]any{"id": taskNumber(1), "app": app, "name": name, "kind": "function", "version": 2}
	}
	deployed := func(w http.ResponseWriter, r *http.Request) {
		found := []any{}
		switch q := r.URL.Query(); {
		case q.Get("name") == "both":
			found = []any{workload("web", "both"), workload("math", "both")}
		case q.Get("name") == "add" || q.Get("id") != "":
			found = []any{workload("math", "add")}
		}
		replyJSON(map[string]any{"workloads": found})(w, r)
	}
	const start, stop, remove = "POST /apps/math/workloads/function/add/start", "POST /apps/math/workloads/function/add/stop", "DELETE /apps/math/workloads/function/add"
	routes := map[string]route{"GET /workloads": deployed, start: replyJSON(workload("math", "add")), stop: replyJSON(workload("math", "add")), remove: replyJSON(workload("math", "add"))}
	for name, test := range map[string]struct {
		act   func(ctx context.Context) (WorkloadInfo, error)
		calls string
		body  string
		want  any
	}{
		"start by id": {act: func(ctx context.Context) (WorkloadInfo, error) {
			return Deployments{}.Start(ctx, taskNumber(1).String())
		}, calls: start, body: "{}"},
		"start a version":         {act: func(ctx context.Context) (WorkloadInfo, error) { return Deployments{}.Start(ctx, "add-v5") }, calls: start, body: `{"version":5}`},
		"stop the active version": {act: func(ctx context.Context) (WorkloadInfo, error) { return Deployments{}.Stop(ctx, "add-v2") }, calls: stop},
		"stop another version":    {act: func(ctx context.Context) (WorkloadInfo, error) { return Deployments{}.Stop(ctx, "add-v5") }, want: new(error)},
		"delete by name":          {act: func(ctx context.Context) (WorkloadInfo, error) { return Deployments{}.Delete(ctx, "add") }, calls: remove},
		"delete one version":      {act: func(ctx context.Context) (WorkloadInfo, error) { return Deployments{}.Delete(ctx, "add-v2") }, want: new(error)},
		"a name two apps have":    {act: func(ctx context.Context) (WorkloadInfo, error) { return Deployments{}.Get(ctx, "both") }, want: new(*AmbiguousDeploymentError)},
		"a name nobody has":       {act: func(ctx context.Context) (WorkloadInfo, error) { return Deployments{}.Get(ctx, "gone-v1") }, want: new(*DeploymentNotFoundError)},
	} {
		t.Run(name, func(t *testing.T) {
			platform := newPlatform(t, routes)
			_, err := test.act(t.Context())
			if test.want != nil {
				if !errors.As(err, test.want) {
					t.Fatalf("got %v", err)
				}
				if made := len(platform.calls(stop)) + len(platform.calls(remove)); made != 0 {
					t.Fatal("it was changed anyway")
				}
				return
			}
			made := platform.calls(test.calls)
			if err != nil || len(made) != 1 || string(made[0].body) != test.body {
				t.Fatalf("got %v and %+v", err, made)
			}
		})
	}
}

func TestAttachPrintsAContainersOutputUntilItStops(t *testing.T) {
	newPlatform(t, map[string]route{
		"GET /containers/{id}/output": inTurn(events(drop, map[string]any{"id": 1, "data": "one"}), func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 2, "data": "after " + r.URL.Query().Get("after")})
		}),
		"GET /containers/{id}": replyJSON(map[string]any{"id": taskNumber(1), "state": "stopped", "exit_code": 4}),
	})
	var output strings.Builder
	ended, err := Container{ID: taskNumber(1).String()}.Attach(WithOutput(t.Context(), &output))
	if err != nil || ended.ExitCode == nil || *ended.ExitCode != 4 || output.String() != "one\nafter 1\n" {
		t.Fatalf("got %+v, %v, %q", ended, err, output.String())
	}
}
