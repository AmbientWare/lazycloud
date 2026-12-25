package lazycloud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

const testToken = "test-token"

// fakePlatform is an API server that answers from the routes a test gives it
// and remembers what it was asked.
type fakePlatform struct {
	*httptest.Server

	mu    sync.Mutex
	asked []recordedRequest
}

type recordedRequest struct {
	call string // "POST /tasks/stop", inside the workspace
	path string
	auth string
	task string
	body []byte
}

type route = func(w http.ResponseWriter, r *http.Request)

func (p *fakePlatform) record(r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		// A client that went away is what some tests are about.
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

// calls is every request made to one operation.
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

// newPlatform serves routes and points this process at them, as a program on
// a laptop unless the test says otherwise.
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

// configure gives the process these settings and no others of the SDK's.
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

// drop closes the connection without an answer.
func drop(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }

// inTurn answers each request with the next route, and the last one from
// then on.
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
	const file = "active_profile: work\nprofiles:\n  work: {endpoint: 'work.example', workspace: team, token: from-file, tls: true}\n  other: {endpoint: 'http://other.example/', workspace: spare, token: other-token}\n"
	for name, test := range map[string]struct {
		file     string
		settings map[string]string
		ctx      func(context.Context) context.Context
		want     platform
		refused  string
	}{
		"the active profile": {file: file, want: platform{endpoint: "https://work.example", token: "from-file", workspace: "team"}},
		"a named profile": {
			file: file, settings: map[string]string{"LAZYCLOUD_PROFILE": "other"},
			want: platform{endpoint: "http://other.example", token: "other-token", workspace: "spare"},
		},
		"the environment before the profile": {
			file: file, settings: map[string]string{"LAZYCLOUD_TOKEN": "t", "LAZYCLOUD_WORKSPACE": "w", "LAZYCLOUD_ENDPOINT": "host:1", "LAZYCLOUD_TLS": "false"},
			want: platform{endpoint: "http://host:1", token: "t", workspace: "w"},
		},
		"the context before the environment": {
			file: file, settings: map[string]string{"LAZYCLOUD_WORKSPACE": "w"},
			ctx:  func(ctx context.Context) context.Context { return WithWorkspace(ctx, "chosen") },
			want: platform{endpoint: "https://work.example", token: "from-file", workspace: "chosen"},
		},
		"the container's socket without a token": {
			settings: map[string]string{"LAZYCLOUD_CONTAINER_API": "/run/api.sock", "LAZYCLOUD_WORKSPACE": "w"},
			want:     platform{endpoint: defaultEndpoint, socket: "/run/api.sock", workspace: "w"},
		},
		"no token":          {settings: map[string]string{"LAZYCLOUD_WORKSPACE": "w"}, refused: "no access token"},
		"no workspace":      {settings: map[string]string{"LAZYCLOUD_TOKEN": "t"}, refused: "no workspace"},
		"a missing profile": {file: file, settings: map[string]string{"LAZYCLOUD_PROFILE": "gone"}, refused: "profile not found: gone"},
		"a broken file":     {file: "token: [secret-in-file", refused: "is not valid"},
	} {
		t.Run(name, func(t *testing.T) {
			configure(t, test.settings)
			if test.file != "" {
				path := filepath.Join(os.Getenv("LAZYCLOUD_HOME"), "config.yaml")
				if err := os.WriteFile(path, []byte(test.file), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			ctx := t.Context()
			if test.ctx != nil {
				ctx = test.ctx(ctx)
			}
			got, err := connect(ctx)
			if test.refused != "" {
				var problem *ConfigurationError
				if !errors.As(err, &problem) || !strings.Contains(err.Error(), test.refused) {
					t.Fatalf("got %v, want a ConfigurationError saying %q", err, test.refused)
				}
				if strings.Contains(err.Error(), "secret-in-file") {
					t.Fatalf("the error quotes the file: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got.retryDelay = 0
			if got != test.want {
				t.Fatalf("got %+v, want %+v", got, test.want)
			}
		})
	}
}

func TestTheProfileFileMustBeTheUsersOwn(t *testing.T) {
	const file = "profiles: {default: {workspace: w, token: t}}"
	write := func(t *testing.T, path string, mode os.FileMode) {
		t.Helper()
		if err := errors.Join(os.WriteFile(path, []byte(file), mode), os.Chmod(path, mode)); err != nil {
			t.Fatal(err)
		}
	}
	for name, test := range map[string]struct {
		make    func(t *testing.T, path string)
		refused string
	}{
		"a symlink": {refused: "symlink", make: func(t *testing.T, path string) {
			t.Helper()
			write(t, path+".real", 0o600)
			if err := os.Symlink(path+".real", path); err != nil {
				t.Fatal(err)
			}
		}},
		"a pipe": {refused: "not a regular file", make: func(t *testing.T, path string) {
			t.Helper()
			if err := syscall.Mkfifo(path, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		"a readable file is closed to others": {make: func(t *testing.T, path string) { t.Helper(); write(t, path, 0o644) }},
	} {
		t.Run(name, func(t *testing.T) {
			configure(t, nil)
			path := filepath.Join(os.Getenv("LAZYCLOUD_HOME"), "config.yaml")
			test.make(t, path)
			_, err := connect(t.Context())
			if test.refused != "" {
				if err == nil || !strings.Contains(err.Error(), test.refused) {
					t.Fatalf("got %v, want a refusal of %s", err, test.refused)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
				t.Fatalf("the file is %v, %v", info.Mode(), err)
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

func inTask(ctx context.Context, task uuid.UUID) context.Context {
	return context.WithValue(ctx, attemptKey{}, attempt{taskID: task.String(), rootTaskID: task.String()})
}

const noSecret = `{"kind": "function", "name": "add", "gate": "missing_secrets", "message": "no secret KEY", "remedy": "create it"}`

func TestRefusalsAreTypedErrors(t *testing.T) {
	for name, test := range map[string]struct {
		answer route
		want   error
	}{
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
			want: &DeploymentRefusedError{Refusals: []Refusal{{Kind: KindFunction, Name: "add", Gate: api.MissingSecrets, Message: "no secret KEY", Remedy: "create it"}}},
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
		})
	}
}

func TestEveryPageOfAListIsYielded(t *testing.T) {
	platform := newPlatform(t, map[string]route{"GET /maps/settings/keys": func(w http.ResponseWriter, r *http.Request) {
		page := map[string]any{"keys": []string{"a", "b"}, "next_cursor": "after b"}
		if r.URL.Query().Get("cursor") == "after b" {
			page = map[string]any{"keys": []string{"c"}}
		}
		replyJSON(page)(w, r)
	}})
	var keys []string
	for key, err := range (Map[int]{Name: "settings"}).Keys(t.Context()) {
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, key)
	}
	if strings.Join(keys, "") != "abc" || len(platform.calls("GET /maps/settings/keys")) != 2 {
		t.Fatalf("got %v", keys)
	}
}
