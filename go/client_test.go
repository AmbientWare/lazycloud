package lazycloud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"uuid"
)

const testToken = "test-token"

type fakePlatform struct {
	*httptest.Server

	mu    sync.Mutex
	asked []recordedRequest
}

type recordedRequest struct {
	call string
	path string
	auth string
	task string
	body []byte
}

type route = func(w http.ResponseWriter, r *http.Request)

func (p *fakePlatform) record(r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return
	}
	r.Body = io.NopCloser(strings.NewReader(string(body)))
	path := strings.TrimPrefix(r.URL.Path, "/v1/workspaces/main")
	p.mu.Lock()
	defer p.mu.Unlock()
	p.asked = append(p.asked, recordedRequest{
		call: r.Method + " " + path, path: r.URL.RequestURI(), auth: r.Header.Get("Authorization"), task: r.Header.Get("LazyCloud-Task"), body: body,
	})
}

func (p *fakePlatform) calls(call string) []recordedRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	var found []recordedRequest
	for _, asked := range p.asked {
		if asked.call == call {
			found = append(found, asked)
		}
	}
	return found
}

func (p *fakePlatform) handler(t *testing.T, routes map[string]route) http.Handler {
	t.Helper()
	mux := http.NewServeMux()
	for call, answer := range routes {
		method, path, _ := strings.Cut(call, " ")
		mux.HandleFunc(method+" /v1/workspaces/main"+path, answer)
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		refuse(http.StatusNotFound, "not_found", "no "+r.Method+" "+r.URL.Path)(w, r)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.record(r)
		mux.ServeHTTP(w, r)
	})
}

func newPlatform(t *testing.T, routes map[string]route) *fakePlatform {
	t.Helper()
	platform := &fakePlatform{}
	platform.Server = httptest.NewServer(platform.handler(t, routes))
	t.Cleanup(platform.Close)
	configure(t, map[string]string{
		"LAZYCLOUD_ENDPOINT": platform.URL, "LAZYCLOUD_TOKEN": testToken, "LAZYCLOUD_WORKSPACE": "main", "LAZYCLOUD_RETRY_DELAY_SECONDS": "0",
	})
	return platform
}

func configure(t *testing.T, settings map[string]string) {
	t.Helper()
	for _, setting := range os.Environ() {
		if name, _, _ := strings.Cut(setting, "="); strings.HasPrefix(name, "LAZYCLOUD_") {
			t.Setenv(name, "")
		}
	}
	t.Setenv("CONTAINER_ID", "")
	t.Setenv("LAZYCLOUD_HOME", t.TempDir())
	for name, value := range settings {
		t.Setenv(name, value)
	}
}

func replyJSON(value any) route {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(value)
	}
}

func refuse(status int, code, message string) route {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"code": code, "message": message})
	}
}

func done(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }

func drop(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }

func inTurn(routes ...route) route {
	var mu sync.Mutex
	return func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		next := routes[0]
		if len(routes) > 1 {
			routes = routes[1:]
		}
		mu.Unlock()
		next(w, r)
	}
}

func read[T any](t *testing.T, body []byte) T {
	t.Helper()
	var value T
	if err := json.Unmarshal(body, &value); err != nil {
		t.Fatalf("read %q: %v", body, err)
	}
	return value
}

func taskNumber(n int) uuid.UUID {
	return uuid.MustParse(fmt.Sprintf("00000000-0000-4000-8000-%012d", n))
}

func TestCallsGoWhereTheConfigurationSays(t *testing.T) {
	asked := &fakePlatform{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.record(r)
		replyJSON(map[string]any{"name": "jobs", "size": 3})(w, r)
	}))
	t.Cleanup(server.Close)
	host := strings.TrimPrefix(server.URL, "http://")
	file := "active_profile: work\nprofiles:\n" +
		"  work: {endpoint: '" + host + "', workspace: team, token: from-file, tls: false}\n" +
		"  other: {endpoint: '" + server.URL + "/', workspace: spare, token: other-token}\n" +
		"  secure: {endpoint: '" + host + "', workspace: team, token: from-file, tls: true}\n"
	for name, test := range map[string]struct {
		file             string
		settings         map[string]string
		chosen           string
		token, workspace string
		refused          string
	}{
		"the active profile": {file: file, token: "from-file", workspace: "team"},
		"a named profile":    {file: file, settings: map[string]string{"LAZYCLOUD_PROFILE": "other"}, token: "other-token", workspace: "spare"},
		"the environment before the profile": {
			file:     strings.ReplaceAll(file, host, "127.0.0.1:1"),
			settings: map[string]string{"LAZYCLOUD_TOKEN": "t", "LAZYCLOUD_WORKSPACE": "w", "LAZYCLOUD_ENDPOINT": host, "LAZYCLOUD_TLS": "false"},
			token:    "t", workspace: "w",
		},
		"the context before the environment": {
			file: file, settings: map[string]string{"LAZYCLOUD_WORKSPACE": "w"}, chosen: "chosen", token: "from-file", workspace: "chosen",
		},
		"nothing in the clear where TLS is asked for": {file: file, settings: map[string]string{"LAZYCLOUD_PROFILE": "secure"}, refused: "HTTPS"},
		"no token":          {settings: map[string]string{"LAZYCLOUD_WORKSPACE": "w"}, refused: "no access token"},
		"no workspace":      {settings: map[string]string{"LAZYCLOUD_TOKEN": "t"}, refused: "no workspace"},
		"a missing profile": {file: file, settings: map[string]string{"LAZYCLOUD_PROFILE": "gone"}, refused: "profile not found: gone"},
		"a broken file":     {file: "token: [secret-in-file", refused: "is not valid"},
	} {
		t.Run(name, func(t *testing.T) {
			configure(t, test.settings)
			t.Setenv("LAZYCLOUD_RETRY_DELAY_SECONDS", "0")
			if test.file != "" {
				path := filepath.Join(os.Getenv("LAZYCLOUD_HOME"), "config.yaml")
				if err := os.WriteFile(path, []byte(test.file), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			ctx := t.Context()
			if test.chosen != "" {
				ctx = WithWorkspace(ctx, test.chosen)
			}
			asked.asked = nil
			_, err := Queue[int]{Name: "jobs"}.Len(ctx)
			if test.refused != "" {
				if err == nil || !strings.Contains(err.Error(), test.refused) || strings.Contains(err.Error(), "secret-in-file") || len(asked.asked) != 0 {
					t.Fatalf("got %v after %d calls, want %q", err, len(asked.asked), test.refused)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := asked.asked[0]; got.auth != "Bearer "+test.token || got.path != "/v1/workspaces/"+test.workspace+"/queues/jobs" {
				t.Fatalf("asked %s with %q", got.path, got.auth)
			}
		})
	}
}

func TestInAContainerCallsUseTheSocketAndNameTheirTask(t *testing.T) {
	folder, err := os.MkdirTemp("", "lc") // A socket's path is short.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(folder) })
	socket := filepath.Join(folder, "api.sock")
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	platform := &fakePlatform{}
	platform.Server = httptest.NewUnstartedServer(platform.handler(t, map[string]route{"GET /queues/jobs": replyJSON(map[string]any{"name": "jobs", "size": 3})}))
	_ = platform.Listener.Close()
	platform.Listener = listener
	platform.Start()
	t.Cleanup(platform.Close)
	configure(t, map[string]string{"LAZYCLOUD_CONTAINER_API": socket, "LAZYCLOUD_WORKSPACE": "main", "CONTAINER_ID": "c"})

	size, err := Queue[int]{Name: "jobs"}.Len(inTask(t.Context(), taskNumber(1)))
	if err != nil || size != 3 {
		t.Fatalf("got %d, %v", size, err)
	}
	asked := platform.calls("GET /queues/jobs")
	if len(asked) != 1 || asked[0].auth != "" || asked[0].task != taskNumber(1).String() {
		t.Fatalf("asked %+v", asked)
	}
}

func TestAHandleNeverShowsTheTokenItCallsWith(t *testing.T) {
	platform := newPlatform(t, map[string]route{
		addSubmit:                         replyJSON(map[string]any{"tasks": []any{task(1, TaskQueued)}}),
		"POST /instances":                 replyJSON(container()),
		"POST /containers/{id}/connect":   replyJSON(container()),
		"POST /containers/{id}/processes": process(true, ""),
	})
	installCLI(t, `echo '{"release_id": "`+taskNumber(7).String()+`"}'`)
	call, err := localAdd().Spawn(t.Context(), addInput{})
	if err != nil {
		t.Fatal(err)
	}
	found, err := TaskFromID(t.Context(), call.ID())
	if err != nil {
		t.Fatal(err)
	}
	pod, err := NewApp("math").Pod("web", PodOptions{}).Create(t.Context(), PodRun{ReleaseID: taskNumber(7).String()})
	if err != nil {
		t.Fatal(err)
	}
	sandbox, err := ConnectSandbox(t.Context(), taskNumber(1).String(), SandboxConnect{})
	if err != nil {
		t.Fatal(err)
	}
	command, err := sandbox.Start(t.Context(), SandboxCommand{Args: []string{"make"}})
	if err != nil {
		t.Fatal(err)
	}
	if call.String() != call.ID() || fmt.Sprint(call) != call.ID() {
		t.Errorf("a call prints as %v, want its id", call)
	}
	for name, handle := range map[string]any{
		"a call": call, "a call's value": *call, "a task": found, "calls": []*Call[int]{call}, "a pod's container": pod, "a container": pod.Container,
		"a sandbox": sandbox, "a sandbox's value": *sandbox, "its files": sandbox.Files, "its docker": sandbox.Docker, "its process": command, "its process's value": *command,
		"a failed map": &MapSubmissionError{Submitted: []*Task{found}, Err: io.EOF},
	} {
		var logged strings.Builder
		slog.New(slog.NewTextHandler(&logged, nil)).Info("text", "handle", handle)
		slog.New(slog.NewJSONHandler(&logged, nil)).Info("json", "handle", handle)
		if shown := fmt.Sprintf("%v %+v %#v %s", handle, handle, handle, handle) + logged.String(); strings.Contains(shown, testToken) {
			t.Errorf("%s shows the token: %s", name, shown)
		}
	}
	if asked := platform.calls(addSubmit); len(asked) != 1 || asked[0].auth != "Bearer "+testToken {
		t.Errorf("called with %+v", asked)
	}
}

func inTask(ctx context.Context, task uuid.UUID) context.Context {
	return context.WithValue(ctx, attemptKey{}, attempt{taskID: task.String(), rootTaskID: task.String()})
}

const noSecret = `{"kind": "function", "name": "add", "gate": "missing_secrets", "message": "no secret KEY", "remedy": "create it"}`

func TestRefusalsAreTypedErrors(t *testing.T) {
	for name, test := range map[string]struct {
		answer  route
		want    error
		missing bool
	}{
		"what is not there": {
			answer: refuse(http.StatusNotFound, "not_found", "no queue"), want: &APIError{StatusCode: 404, Code: CodeNotFound, Message: "no queue"}, missing: true,
		},
		"the platform's own": {answer: refuse(http.StatusConflict, "conflict", "taken"), want: &APIError{StatusCode: 409, Code: CodeConflict, Message: "taken"}},
		"a proxy's": {
			answer: func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "bad gateway", http.StatusBadGateway) },
			want:   &APIError{StatusCode: 502, Message: "bad gateway"},
		},
		"a workload it will not deploy": {
			answer: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"code": "invalid_request", "message": "refused", "refusals": [` + noSecret + `]}`))
			},
			want: &DeploymentRefusedError{Refusals: []Refusal{{Kind: KindFunction, Name: "add", Gate: GateMissingSecrets, Message: "no secret KEY", Remedy: "create it"}}},
		},
		"a redirect": {
			answer: func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "http://elsewhere.invalid/", http.StatusFound)
			},
			want: &APIError{StatusCode: 302, Message: "Found"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			newPlatform(t, map[string]route{"DELETE /queues/jobs": test.answer})
			err := Queue[int]{Name: "jobs"}.Delete(t.Context())
			if !reflect.DeepEqual(err, test.want) {
				t.Fatalf("got %v, want %v", err, test.want)
			}
			if errors.Is(err, fs.ErrNotExist) != test.missing {
				t.Fatalf("%v is fs.ErrNotExist: %t", err, !test.missing)
			}
		})
	}
}
