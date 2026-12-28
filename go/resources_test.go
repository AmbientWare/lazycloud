package lazycloud

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func container() map[string]any {
	return map[string]any{"id": taskNumber(1), "release_id": taskNumber(7), "state": "ready"}
}

func runningSandbox(t *testing.T, routes map[string]route) (*SandboxInstance, *fakePlatform) {
	t.Helper()
	routes["POST /containers/{id}/connect"] = replyJSON(container())
	platform := newPlatform(t, routes)
	sandbox, err := ConnectSandbox(t.Context(), taskNumber(1), 0)
	if err != nil {
		t.Fatal(err)
	}
	return sandbox, platform
}

func TestASandboxNobodyReceivesIsStopped(t *testing.T) {
	stop := "POST /containers/" + taskNumber(1) + "/stop"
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
			sandbox, err := NewApp("math").Sandbox("box", SandboxOptions{Ports: []int{80}}).CreateFromSnapshot(ctx, taskNumber(3), 0)
			if (sandbox != nil) != test.created || (len(platform.calls(stop)) == 0) != test.created {
				t.Fatalf("got %v, %v and %d stops", sandbox, err, len(platform.calls(stop)))
			}
			var failed *SandboxConnectionError
			if !test.created && (!errors.As(err, &failed) || failed.CleanupError != nil || !strings.Contains(err.Error(), test.want.Error())) {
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
	asked := strings.ReplaceAll(processes, "{id}", taskNumber(1))
	t.Run("its start had no answer", func(t *testing.T) {
		sandbox, platform := runningSandbox(t, map[string]route{processes: drop})
		_, err := sandbox.Run(t.Context(), SandboxCommand{Command: []string{"make"}})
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
		_, err := sandbox.Run(ctx, SandboxCommand{Command: []string{"make"}})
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
	started, err := sandbox.Start(t.Context(), SandboxCommand{Command: []string{"make"}})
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

func TestAListingThePlatformCutShortIsAnError(t *testing.T) {
	sandbox, _ := runningSandbox(t, map[string]route{
		"GET /containers/{id}/files": replyJSON(map[string]any{"files": []any{map[string]any{"name": "a"}}, "truncated": true}),
	})
	_, err := sandbox.Files.List(t.Context(), "/data")
	if err == nil {
		t.Fatalf("got %v", err)
	}
}

func TestWaitingForADatabaseThatFailedIsAnError(t *testing.T) {
	newPlatform(t, map[string]route{"GET /databases": replyJSON(map[string]any{"databases": []any{
		map[string]any{"id": taskNumber(4), "name": "main", "engine": "postgres", "status": map[string]any{"phase": "failed"}},
	}})})
	_, err := (Postgres{Name: "main"}).Wait(t.Context())
	if _, ok := errors.AsType[*DatabaseNotReadyError](err); !ok {
		t.Fatalf("got %v", err)
	}
}

func TestADatabaseWaitThatRunsOutSaysWhatItWaitedFor(t *testing.T) {
	database := map[string]any{"id": taskNumber(4), "name": "main", "engine": "postgres", "status": map[string]any{
		"phase": "starting", "reason": "waiting_for_host",
	}}
	ctx, cancel := context.WithCancel(t.Context())
	newPlatform(t, map[string]route{
		"GET /databases":      replyJSON(map[string]any{"databases": []any{database}}),
		"GET /databases/{id}": func(http.ResponseWriter, *http.Request) { cancel() },
	})
	_, err := (Postgres{Name: "main"}).Wait(ctx)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "database main to be ready: it is still starting (waiting for host)") {
		t.Fatalf("got %v", err)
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
	if _, err := (Postgres{Name: "single"}).ReadURL(); !errors.As(err, &unlisted) || !strings.Contains(err.Error(), "HighAvailability") {
		t.Errorf("a single database's read address gave %v", err)
	}
}

func TestAContainerIsOperatedInTheWorkspaceItWasStartedIn(t *testing.T) {
	platform := newPlatform(t, map[string]route{
		"POST /instances": replyJSON(container()), "GET /containers/{id}": replyJSON(container()), "POST /containers/{id}/stop": replyJSON(container()),
	})
	pod, err := NewApp("math").Pod("web", PodOptions{}).Create(t.Context(), PodRun{ReleaseID: taskNumber(7)})
	if err != nil {
		t.Fatal(err)
	}
	elsewhere := WithWorkspace(t.Context(), "elsewhere")
	if _, err := pod.Info(elsewhere); err != nil {
		t.Error(err)
	}
	if err := pod.Stop(elsewhere); err != nil || len(platform.calls("POST /containers/"+pod.ID+"/stop")) != 1 {
		t.Errorf("stopping it gave %v", err)
	}
	if _, err := (Container{ID: pod.ID}).Info(elsewhere); err == nil {
		t.Error("a container named by its id was not looked for in the chosen workspace")
	}
}
