// These tests deploy each app with the CLI to a real API server, then run
// what it stored under the supervisor, on this machine: every runner's side
// of the platform without a container.
package conformance_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/grpc"

	"github.com/AmbientWare/lazycloud/conformance"
	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/pick"
	"github.com/AmbientWare/lazycloud/internal/runtimes"
	"github.com/AmbientWare/lazycloud/internal/supervisor"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

// supervisorPath is the program the agent mounts into every container.
var supervisorPath string

func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

func runTests(m *testing.M) int {
	if err := conformance.UseRepositoryPrograms(".."); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	directory, err := os.MkdirTemp("", "conformance")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() { _ = os.RemoveAll(directory) }()
	supervisorPath = filepath.Join(directory, "supervisor")
	if err := testkit.GoBuild(context.Background(), supervisorPath, "../cmd/supervisor"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return m.Run()
}

func TestEveryRunnerGivesTheSameResults(t *testing.T) {
	t.Parallel()
	languages, err := conformance.Languages(".")
	if err != nil {
		t.Fatal(err)
	}
	cases, err := conformance.Cases(".")
	if err != nil {
		t.Fatal(err)
	}
	cases = slices.DeleteFunc(cases, func(c conformance.Case) bool { return c.Containers })
	for _, language := range languages {
		t.Run(language.Name, func(t *testing.T) {
			t.Parallel()
			s := startServer(t)
			s.Run(t, language.Name, "lazycloud", "deploy", language.App)
			conformance.Check(t, newRunners(t, s, language), cases)
		})
	}
}

// runners is a conformance.Platform with one supervisor per workload,
// started by the first case that needs it.
type runners struct {
	server   *server
	language conformance.Language
	deployed map[string]conformance.Workload
	start    map[string]func() (*runner, error)
}

func newRunners(t *testing.T, s *server, language conformance.Language) *runners {
	t.Helper()
	r := &runners{server: s, language: language, deployed: s.Workloads(t, conformance.AppName), start: map[string]func() (*runner, error){}}
	for name, workload := range r.deployed {
		r.start[name] = sync.OnceValues(func() (*runner, error) {
			var spec apitypes.WorkloadSpec
			if err := json.Unmarshal(workload.Spec, &spec); err != nil {
				return nil, err
			}
			directory := t.TempDir()
			if err := s.unpack(t.Context(), spec.Source.Sha256, directory); err != nil {
				return nil, err
			}
			return startRunner(t, s.Client, spec, directory)
		})
	}
	return r
}

func (r *runners) runner(workload string) (*runner, error) {
	start, ok := r.start[workload]
	if !ok {
		return nil, fmt.Errorf("the app has no workload %q", workload)
	}
	started, err := start()
	if err != nil {
		return nil, fmt.Errorf("start %s: %w", workload, err)
	}
	return started, nil
}

func (r *runners) started(t *testing.T, workload string) *runner {
	t.Helper()
	started, err := r.runner(workload)
	if err != nil {
		t.Fatal(err)
	}
	return started
}

func (r *runners) Call(t *testing.T, call conformance.Call) conformance.Outcome {
	t.Helper()
	return r.started(t, call.Workload).call(t, call.Input)
}

func (r *runners) Contract(t *testing.T, workload string) json.RawMessage {
	t.Helper()
	return r.deployed[workload].Contract(t)
}

func (r *runners) URL(t *testing.T, workload string) string {
	t.Helper()
	r.started(t, workload)
	return "http://" + workload
}

// Client reaches each workload's supervisor by the host in its URL. Like the
// edge, it names every request and tells the caller the name.
func (r *runners) Client() *http.Client {
	return &http.Client{Transport: named{&http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, address string) (net.Conn, error) {
			workload, _, _ := strings.Cut(address, ":")
			started, err := r.runner(workload)
			if err != nil {
				return nil, err
			}
			return (&net.Dialer{}).DialContext(ctx, "unix", started.http)
		},
	}}}
}

type named struct{ next http.RoundTripper }

func (n named) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	id := uuid.NewString()
	req.Header.Set("X-Request-Id", id)
	resp, err := n.next.RoundTrip(req)
	if err == nil {
		resp.Header.Set("X-Request-Id", id)
	}
	return resp, err
}

func (r *runners) Header() http.Header { return http.Header{} }

func (r *runners) RequestOutput(t *testing.T, workload, request string) conformance.Output {
	t.Helper()
	return r.started(t, workload).written(request)
}

func (r *runners) Laptop(t *testing.T, part string) []byte {
	t.Helper()
	command := append(slices.Clone(r.language.Laptop), part)
	return r.server.Run(t, r.language.Name, command[0], command[1:]...)
}

// runner is the agent's side of one container's link: it tells the
// supervisor what to run and keeps what it reports.
type runner struct {
	hostproto.UnimplementedContainerLinkServer
	api      conformance.Client
	spec     apitypes.WorkloadSpec
	http     string
	slots    chan struct{}
	commands chan *hostproto.SupervisorCommand
	ready    chan struct{}
	failed   chan *hostproto.RunnerError

	mu       sync.Mutex
	finished map[string]chan *hostproto.AttemptFinished
	output   map[string]*conformance.Output
}

func startRunner(t *testing.T, api conformance.Client, spec apitypes.WorkloadSpec, directory string) (*runner, error) {
	sockets := testkit.ShortDir(t)
	concurrency := max(1, pick.Value(spec.Concurrency))
	r := &runner{
		api: api, spec: spec, http: filepath.Join(sockets, "http.sock"), slots: make(chan struct{}, concurrency),
		commands: make(chan *hostproto.SupervisorCommand, concurrency+1), ready: make(chan struct{}), failed: make(chan *hostproto.RunnerError, 1),
		finished: map[string]chan *hostproto.AttemptFinished{}, output: map[string]*conformance.Output{},
	}
	runtime, err := runtimes.Of(*spec.Runtime)
	if err != nil {
		return nil, err
	}
	configure := &hostproto.Configure{
		Handler: *spec.Handler, Slots: int32(concurrency), InProcess: pick.Value(spec.InProcess), RunnerCommand: runtime.Command(),
		WorkingDirectory: directory, Hooks: hooks(spec.LifecycleHooks),
	}
	if spec.Http != nil {
		configure.Slots = int32(pick.Or(spec.Http.Workers, 1))
		configure.HttpSocket = r.http
		// The edge would hold back what a container has no room for; here every
		// case's request arrives at once.
		configure.Http = &hostproto.HttpServing{Kind: httpKinds()[spec.Http.Kind], Concurrency: 100}
	}
	r.commands <- &hostproto.SupervisorCommand{Body: &hostproto.SupervisorCommand_Configure{Configure: configure}}

	socket := filepath.Join(sockets, "link.sock")
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", socket)
	if err != nil {
		return nil, fmt.Errorf("listen as the agent: %w", err)
	}
	link := grpc.NewServer()
	hostproto.RegisterContainerLinkServer(link, r)
	var serving sync.WaitGroup
	serving.Go(func() { _ = link.Serve(listener) })
	t.Cleanup(func() { link.Stop(); serving.Wait() })

	container := exec.CommandContext(context.Background(), supervisorPath)
	// Nothing of this machine's: a workload that found a login here would call
	// the platform it is for.
	container.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + sockets, "HOSTNAME=conformance", "CONTAINER_ID=" + uuid.NewString(), "LAZYCLOUD_WORKSPACE=ws",
		supervisor.SocketEnv + "=" + socket, supervisor.APISocketEnv + "=" + filepath.Join(sockets, "api.sock"),
	}
	var log bytes.Buffer
	container.Stderr = &log
	if err := container.Start(); err != nil {
		return nil, fmt.Errorf("start the supervisor: %w", err)
	}
	exited := make(chan struct{})
	go func() { _ = container.Wait(); close(exited) }()
	t.Cleanup(func() { _ = container.Process.Signal(syscall.SIGTERM); <-exited })
	select {
	case <-r.ready:
		return r, nil
	case failure := <-r.failed:
		return nil, fmt.Errorf("%s: %s: %s", failure.GetType(), failure.GetMessage(), failure.GetTraceback())
	case <-exited:
		return nil, fmt.Errorf("the supervisor ended: %s", &log)
	}
}

func httpKinds() map[apitypes.HttpKind]hostproto.HttpKind {
	return map[apitypes.HttpKind]hostproto.HttpKind{
		apitypes.HttpKindEndpoint: hostproto.HttpKind_HTTP_KIND_ENDPOINT,
		apitypes.HttpKindWeb:      hostproto.HttpKind_HTTP_KIND_WEB,
		apitypes.HttpKindRealtime: hostproto.HttpKind_HTTP_KIND_REALTIME,
	}
}

func hooks(h *apitypes.LifecycleHooks) *hostproto.LifecycleHooks {
	if h == nil {
		return nil
	}
	return &hostproto.LifecycleHooks{
		OnStart: pick.Value(h.OnStart), OnRunning: pick.Value(h.OnRunning), OnSuccess: pick.Value(h.OnSuccess), OnError: pick.Value(h.OnError),
		OnRetry: pick.Value(h.OnRetry), OnFailure: pick.Value(h.OnFailure), OnFinish: pick.Value(h.OnFinish),
	}
}

func (r *runner) Connect(stream hostproto.ContainerLink_ConnectServer) error {
	go func() {
		for {
			select {
			case command := <-r.commands:
				if stream.Send(command) != nil {
					return
				}
			case <-stream.Context().Done():
				return
			}
		}
	}()
	for {
		message, err := stream.Recv()
		if err != nil {
			return err
		}
		switch body := message.GetBody().(type) {
		case *hostproto.SupervisorMessage_Ready:
			close(r.ready)
		case *hostproto.SupervisorMessage_LoadFailed:
			r.failed <- body.LoadFailed.GetError()
		case *hostproto.SupervisorMessage_Finished:
			r.mu.Lock()
			finished := r.finished[body.Finished.GetAttemptId()]
			r.mu.Unlock()
			finished <- body.Finished
		case *hostproto.SupervisorMessage_Output:
			r.keep(body.Output)
		default:
		}
	}
}

// API answers the workload's own calls as the test's user, since no host
// holds the container.
func (r *runner) API(stream hostproto.ContainerLink_APIServer) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	head, body := first.GetHead(), bytes.NewBuffer(first.GetBody())
	for {
		more, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		body.Write(more.GetBody())
	}
	req, err := http.NewRequestWithContext(stream.Context(), head.GetMethod(), r.api.Endpoint+head.GetTarget(), body)
	if err != nil {
		return err
	}
	hostproto.HeadersIn(req.Header, head.GetHeaders())
	req.Header.Set("Authorization", r.api.Header().Get("Authorization"))
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	answer := &hostproto.ResponseHead{Status: int32(resp.StatusCode), Headers: hostproto.HeadersOut(resp.Header)}
	if err := stream.Send(&hostproto.APIResponse{Head: answer}); err != nil {
		return err
	}
	return hostproto.SendChunks(resp.Body, hostproto.APIChunk, func(chunk []byte) error {
		return stream.Send(&hostproto.APIResponse{Body: chunk})
	})
}

func (r *runner) keep(chunk *hostproto.OutputChunk) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := chunk.GetAttemptId() + chunk.GetRequestId()
	if r.output[key] == nil {
		r.output[key] = &conformance.Output{}
	}
	lines := &r.output[key].Stdout
	if chunk.GetStream() == hostproto.LogStream_LOG_STREAM_STDERR {
		lines = &r.output[key].Stderr
	}
	*lines = append(*lines, chunk.GetData())
}

func (r *runner) written(key string) conformance.Output {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.output[key] == nil {
		return conformance.Output{}
	}
	return conformance.Output{Stdout: slices.Clone(r.output[key].Stdout), Stderr: slices.Clone(r.output[key].Stderr)}
}

// call runs a task's attempts as its retry policy allows.
func (r *runner) call(t *testing.T, input json.RawMessage) conformance.Outcome {
	t.Helper()
	r.slots <- struct{}{}
	defer func() { <-r.slots }()
	task := uuid.NewString()
	attempts := 1
	if r.spec.RetryPolicy != nil {
		attempts = r.spec.RetryPolicy.MaxAttempts
	}
	var outcome conformance.Outcome
	for number := 1; ; number++ {
		attempt := uuid.NewString()
		finished := make(chan *hostproto.AttemptFinished, 1)
		r.mu.Lock()
		r.finished[attempt] = finished
		r.mu.Unlock()
		r.commands <- &hostproto.SupervisorCommand{Body: &hostproto.SupervisorCommand_Run{Run: &hostproto.RunAttempt{
			TaskId: task, RootTaskId: task, AttemptId: attempt, Input: input, AttemptNumber: int32(number), MaxAttempts: int32(attempts),
		}}}
		var end *hostproto.AttemptFinished
		select {
		case end = <-finished:
		case <-t.Context().Done():
			t.Fatal("the attempt did not finish")
		}
		written := r.written(attempt)
		outcome.Output.Stdout = append(outcome.Output.Stdout, written.Stdout...)
		outcome.Output.Stderr = append(outcome.Output.Stderr, written.Stderr...)
		if end.GetFailure() == nil {
			outcome.Result, outcome.Failure = end.GetSuccess().GetResult(), nil
			return outcome
		}
		outcome.Failure = failure(end.GetFailure())
		if number == attempts {
			return outcome
		}
	}
}

func failure(f *hostproto.TaskFailure) *apitypes.TaskFailure {
	if f.GetKind() == hostproto.AttemptFailureKind_ATTEMPT_FAILURE_KIND_CRASHED {
		crash := execution.CrashFailure(f.GetError().GetMessage())
		return &apitypes.TaskFailure{Kind: apitypes.FailureKind(crash.Kind), Type: &crash.Type, Message: crash.Message}
	}
	e := f.GetError()
	return &apitypes.TaskFailure{Kind: apitypes.FailureKindUserError, Type: &e.Type, Message: e.GetMessage(), Traceback: &e.Traceback}
}
