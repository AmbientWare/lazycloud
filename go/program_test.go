package lazycloud_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"

	lazycloud "github.com/AmbientWare/lazycloud-go"
)

// programEnv makes the test binary the program whose main package a user
// would write, so the CLI's and the supervisor's side of it can be tested.
const programEnv = "LAZYCLOUD_TEST_PROGRAM"

func TestMain(m *testing.M) {
	switch os.Getenv(programEnv) {
	case "demo":
		lazycloud.Main(nil, demoApp())
	case "options":
		lazycloud.Main(nil, optionsApp())
	case "local":
		app := lazycloud.NewApp("demo")
		lazycloud.Main(func(context.Context) error { return errors.New("ran in " + app.Package) }, app)
	case "broken":
		lazycloud.Main(nil, brokenApps()...)
	}
	os.Exit(m.Run())
}

type addInput struct {
	A     int  `json:"a"`
	B     int  `json:"b"`
	Scale *int `json:"scale" default:"1"`
}

type point struct {
	X    int     `json:"x"`
	Y    float64 `json:"y" default:"2"`
	Note *string `json:"note"`
}

type node struct {
	Name     string `json:"name"`
	Children []node `json:"children,omitempty"`
}

type everyType struct {
	Points []point           `json:"points"`
	Loose  map[string]any    `json:"loose"`
	Counts map[string]int    `json:"counts"`
	When   time.Time         `json:"when"`
	Point  point             `json:"point"`
	Level  string            `json:"level" default:"low" schema:"enum=low|high"`
	Limit  *int              `json:"limit"`
	Tags   []string          `json:"tags,omitempty" schema:"enum=a|b"`
	Raw    any               `json:"raw,omitempty"`
	Exact  bool              `json:"exact,omitzero"`
	Labels map[string]string `json:"labels" default:"{\"k\":\"v\"}"`
	Day    lazycloud.Date    `json:"day" default:"2026-12-25"`
	Tree   node              `json:"tree" default:"{\"name\":\"root\"}"`
	hidden int
}

// flood is a line over an output frame's limit that no limit divides evenly
// into characters.
var flood = strings.Repeat("é", 200_000)

type boom struct{ reason string }

func (b *boom) Error() string { return b.reason }

type modeInput struct {
	Mode string `json:"mode"`
}

func demoApp() *lazycloud.App {
	app := lazycloud.NewApp("demo")
	loaded := false

	app.Function("add", func(ctx context.Context, in addInput) (int, error) {
		fmt.Println("adding on stdout")
		_, _ = fmt.Fprintln(lazycloud.ErrorOutput(ctx), "adding on stderr")
		return (in.A + in.B) * *in.Scale, nil
	})
	app.Function("every_type", func(_ context.Context, in everyType) (everyType, error) {
		in.hidden++
		return in, nil
	})
	app.Function("tree", func(context.Context, lazycloud.None) (node, error) { return node{}, nil })
	app.Function("fail", func(_ context.Context, in modeInput) (any, error) {
		switch in.Mode {
		case "error":
			return nil, &boom{"exploded"}
		case "panic":
			panic("out of cheese")
		case "none":
			return lazycloud.None{}, nil
		}
		return func() {}, nil
	})
	record := func(name string) lazycloud.AttemptHook {
		return func(ctx context.Context, about lazycloud.AttemptContext) error {
			_, _ = fmt.Fprintf(lazycloud.Output(ctx), "%s task=%s root=%s parent=%s attempt=%d/%d err=%v retrying=%t timed=%t\n",
				name, lazycloud.TaskID(ctx), about.RootTaskID, about.ParentTaskID, about.Attempt, about.MaxAttempts, about.Err, about.Retrying, about.Duration > 0)
			if name == "running" {
				panic("a hook's failure changes nothing")
			}
			return nil
		}
	}
	app.Function("hooked", func(ctx context.Context, in modeInput) (string, error) {
		if !loaded {
			return "", errors.New("OnStart did not run")
		}
		if in.Mode == "error" {
			return "", &boom{"exploded"}
		}
		return lazycloud.TaskID(ctx) + " of " + lazycloud.RootTaskID(ctx), nil
	}, lazycloud.FunctionOptions{
		OnStart: []lazycloud.StartHook{func(_ context.Context, about lazycloud.StartupContext) error {
			loaded = true
			fmt.Printf("start %s in %s/%s\n", about.Handler, about.Workspace, about.ContainerID)
			return nil
		}},
		Hooks: lazycloud.Hooks{
			OnRunning: []lazycloud.AttemptHook{record("running")},
			OnSuccess: []lazycloud.AttemptHook{record("success")},
			OnError:   []lazycloud.AttemptHook{record("error")},
			OnRetry:   []lazycloud.AttemptHook{record("retry")},
			OnFailure: []lazycloud.AttemptHook{record("failure")},
			OnFinish:  []lazycloud.AttemptHook{record("finish")},
		},
	})
	app.Function("never_starts", func(context.Context, lazycloud.None) (lazycloud.None, error) {
		return lazycloud.None{}, nil
	}, lazycloud.FunctionOptions{OnStart: []lazycloud.StartHook{
		func(context.Context, lazycloud.StartupContext) error { return &boom{"no model"} },
	}})
	app.Function("child", func(ctx context.Context, _ lazycloud.None) (string, error) {
		held := `echo "environment [$LAZYCLOUD_RUNNER_FD$LAZYCLOUD_HTTP_FD], sockets: $(ls -l /proc/self/fd | grep -c socket:)"`
		seen, err := exec.CommandContext(ctx, "sh", "-c", held).Output()
		return strings.TrimSpace(string(seen)), err
	})
	app.Function("floods", func(ctx context.Context, _ lazycloud.None) (lazycloud.None, error) {
		_, err := fmt.Fprint(lazycloud.Output(ctx), "x", flood)
		return lazycloud.None{}, err
	})
	app.Function("waits", func(ctx context.Context, _ lazycloud.None) (lazycloud.None, error) {
		<-ctx.Done()
		return lazycloud.None{}, ctx.Err()
	})
	// Two attempts meet before either answers, so both must run at once.
	meet := make(chan string)
	app.Function("together", func(ctx context.Context, in modeInput) (string, error) {
		_, _ = fmt.Fprint(lazycloud.Output(ctx), "from "+in.Mode)
		slog.WarnContext(ctx, "logged", "by", in.Mode)
		select {
		case meet <- in.Mode:
			return <-meet, nil
		case other := <-meet:
			meet <- in.Mode
			return other, nil
		}
	})

	app.Endpoint("shapes", func(ctx context.Context, in modeInput) (any, error) {
		_, _ = fmt.Fprintln(lazycloud.Output(ctx), "shaping", in.Mode)
		switch in.Mode {
		case "text":
			return "hello", nil
		case "bytes":
			return []byte{0, 1}, nil
		case "created":
			return lazycloud.Reply[any]{Status: 201, Header: http.Header{"x-made": {"yes"}}, Body: point{X: 1}}, nil
		case "retyped":
			return lazycloud.Reply[string]{Header: http.Header{"content-type": {"text/html"}}, Body: "<p>"}, nil
		case "informational":
			return lazycloud.Reply[string]{Status: 103}, nil
		case "beyond":
			return lazycloud.Reply[string]{Status: 600}, nil
		case "error":
			return nil, &boom{"exploded"}
		case "panic":
			panic("out of cheese")
		case "stop":
			return "finished", terminateSelf()
		}
		return nil, nil
	})
	app.Endpoint("add_points", func(_ context.Context, in struct {
		Values []any `json:"values"`
		Exact  bool  `json:"exact,omitzero"`
	}) ([]any, error) {
		return append(in.Values, in.Exact), nil
	})
	app.Endpoint("download", func(context.Context, lazycloud.None) (lazycloud.Reply[[]byte], error) {
		return lazycloud.Reply[[]byte]{}, nil
	})

	site := http.NewServeMux()
	site.HandleFunc("GET /events", func(w http.ResponseWriter, r *http.Request) {
		for n := range 3 {
			_, _ = fmt.Fprintf(w, "data: %d\n\n", n)
			_ = http.NewResponseController(w).Flush()
		}
		_, _ = fmt.Fprintln(lazycloud.Output(r.Context()), "served", r.RemoteAddr)
	})
	site.HandleFunc("GET /panic", func(http.ResponseWriter, *http.Request) { panic("out of cheese") })
	site.HandleFunc("GET /socket", func(w http.ResponseWriter, r *http.Request) {
		socket, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		if err := terminateSelf(); err != nil {
			panic(err)
		}
		<-r.Context().Done()
		_ = socket.Write(context.WithoutCancel(r.Context()), websocket.MessageText, []byte("finished"))
		_ = socket.Close(websocket.StatusServiceRestart, "")
	})
	app.Web("site", site)

	app.Realtime("talk", func(_ context.Context, message string) (any, error) {
		switch message {
		case "none":
			return nil, nil
		case "bytes":
			return []byte{0, 1}, nil
		case "channel":
			words := make(chan string, 2)
			words <- "a"
			words <- "b"
			close(words)
			return words, nil
		case "sequence":
			return iter.Seq[int](func(yield func(int) bool) { _ = yield(1) && yield(2) }), nil
		case "stop":
			return "finished", terminateSelf()
		case "fails":
			return iter.Seq2[int, error](func(yield func(int, error) bool) { _ = yield(1, nil) && yield(0, &boom{"exploded"}) }), nil
		}
		return map[string]string{"heard": message}, nil
	})
	app.Realtime("sum", func(_ context.Context, in addInput) (int, error) { return in.A + in.B, nil })
	return app
}

// terminateSelf is the supervisor's signal, sent while a handler runs.
func terminateSelf() error { return syscall.Kill(os.Getpid(), syscall.SIGTERM) }

func optionsApp() *lazycloud.App {
	app := lazycloud.NewApp("demo")
	nothing := func(context.Context, lazycloud.None) (lazycloud.None, error) { return lazycloud.None{}, nil }
	start := []lazycloud.StartHook{func(context.Context, lazycloud.StartupContext) error { return nil }}
	hook := []lazycloud.AttemptHook{func(context.Context, lazycloud.AttemptContext) error { return nil }}
	database := lazycloud.Postgres{Name: "main", Disk: "20Gi", HighAvailability: true}
	cache := lazycloud.Valkey{Name: "cache", Cache: true}

	app.Function("fn", nothing)
	app.Endpoint("en", nothing)
	app.Web("web", http.NotFoundHandler())
	app.Realtime("rt", nothing)
	app.Pod("pod", lazycloud.PodOptions{Ports: map[string]int{"http": 80}})
	app.Devbox("box", lazycloud.DevboxOptions{RootDisk: "20Gi", Memory: "1Gi", Agents: []lazycloud.AgentHarness{lazycloud.Codex}})
	app.Sandbox("sb", lazycloud.SandboxOptions{Ports: []int{80}})

	app.Function("fn2", nothing, lazycloud.FunctionOptions{
		CPU: 0.5, CPULimit: 2, Memory: "512Mi", MemoryLimit: "1Gi", Disk: "20Gi",
		GPU: []lazycloud.GPUType{lazycloud.T4, lazycloud.AnyGPU}, GPUCount: 2,
		Env: map[string]string{"A": "1"}, Secrets: []string{"S", "S"}, Metadata: map[string]any{"team": "x"},
		Volumes: []lazycloud.VolumeMount{
			lazycloud.Volume{Name: "data"},
			lazycloud.CloudBucket{Name: "bkt", MountPath: "/b", Prefix: "p", ReadOnly: true, AccessKey: "AK", SecretKey: "SK"},
		},
		Databases: []lazycloud.DatabaseUse{
			database, database.Credential("app", ""), cache.Credential("reader", lazycloud.ReadOnly),
		},
		Preemptible: new(false), Region: "us-east", AvailabilityZone: "use1-az1", Docker: true,
		Timeout: time.Minute, Concurrency: 4, InProcess: true, Cron: "@hourly", KeepWarm: new(time.Duration(0)),
		MaxPendingTasks: 5, Autoscaler: &lazycloud.Autoscaler{MinContainers: 1, MaxContainers: 3},
		Retries: new(1), RetryPolicy: &lazycloud.RetryPolicy{
			MaxAttempts: 3, Delay: 1500 * time.Millisecond, Backoff: lazycloud.BackoffExponential,
			MaxDelay: 9 * time.Second, RetryOn: []lazycloud.FailureKind{lazycloud.FailureTimeout},
		},
		CallbackURL: " https://x.test/cb ", Authorized: new(false), OnStart: start,
		OnRunning: hook, OnSuccess: hook, OnError: hook, OnRetry: hook, OnFailure: hook, OnFinish: hook,
		Image: &lazycloud.Image{ID: "img_1"},
	})
	app.Endpoint("en2", nothing, lazycloud.EndpointOptions{
		Route: "x", Domain: "API.x.test.", Methods: []string{"get"}, Workers: 2, Concurrency: 3,
		Checkpoint: true, RetryPolicy: &lazycloud.RetryPolicy{MaxAttempts: 3, Delay: time.Minute}, RetryDelay: time.Second, Machine: "gpu-1", OnStart: start,
		Image: &lazycloud.Image{
			Base: "debian:trixie", Commands: []string{"true"}, Env: map[string]string{"B": "2"},
			Credentials: map[string]string{"REGISTRY_USERNAME": "me", "REGISTRY_PASSWORD": ""},
			Include:     []string{"./doc.go", "."}, Secrets: []string{"T"}, GPU: lazycloud.T4, Architecture: lazycloud.ARM64,
		},
	})
	app.Pod("pod2", lazycloud.PodOptions{
		Command: []string{"run"}, Authorized: new(true), TCP: true, SSH: true,
		BlockNetwork: true, AllowList: []string{}, Disks: []lazycloud.Disk{{Name: "root"}},
		HealthCheck: &lazycloud.HealthCheck{Path: "/h", Port: 81},
		Checkpoint:  &lazycloud.Checkpoint{ReadinessPath: "/r", ReadinessPort: 80},
	})
	app.Sandbox("sb2", lazycloud.SandboxOptions{Command: []string{"sh"}, AllowList: []string{"10.0.0.0/8"}, SyncLocalDir: true, KeepWarm: new(lazycloud.KeepWarmAlways)})
	return app
}

func brokenApps() []*lazycloud.App {
	app := lazycloud.NewApp("demo")
	nothing := func(context.Context, lazycloud.None) (lazycloud.None, error) { return lazycloud.None{}, nil }
	app.Function("twice", nothing)
	app.Function("twice", nothing)
	app.Function("takes_bytes", func(_ context.Context, in struct{ Data []byte }) (lazycloud.None, error) {
		return lazycloud.None{}, nil
	})
	app.Function("takes_text", func(context.Context, string) (chan int, error) { return nil, nil })
	app.Function("bad_default", func(_ context.Context, in struct {
		N int `default:"\"x\""`
	}) (time.Duration, error) {
		return 0, nil
	})
	app.Endpoint("bad options", nothing, lazycloud.EndpointOptions{
		Memory: "lots", Region: "us-east", Machine: "gpu-1", GPU: []lazycloud.GPUType{lazycloud.AnyGPU, lazycloud.T4},
		CallbackURL: "ftp://x", Timeout: time.Millisecond,
		Autoscaler: &lazycloud.Autoscaler{MinContainers: 2}, Methods: []string{"FETCH"},
		Image:     &lazycloud.Image{Base: "debian", Dockerfile: "Dockerfile"},
		Databases: []lazycloud.DatabaseUse{lazycloud.Postgres{Name: "main-ro"}, lazycloud.Valkey{Name: "v", Cache: true, Disk: "1Gi"}},
		Volumes:   []lazycloud.VolumeMount{lazycloud.CloudBucket{Name: "bkt", MountPath: "/b"}},
	})
	app.Devbox("box", lazycloud.DevboxOptions{RootDisk: "1Gi", Image: &lazycloud.Image{ID: "img_1"}})
	return []*lazycloud.App{app, lazycloud.NewApp("demo"), lazycloud.NewApp("My App")}
}

func parsed(t *testing.T, text string) any {
	t.Helper()
	var value any
	if err := json.Unmarshal([]byte(text), &value); err != nil {
		t.Fatalf("%v in %s", err, text)
	}
	return value
}
