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
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/AmbientWare/lazycloud/conformance"
	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/hostsession"
	"github.com/AmbientWare/lazycloud/internal/pick"
	"github.com/AmbientWare/lazycloud/internal/supervisor"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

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
	cases, err := conformance.Cases(".", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, language := range languages {
		t.Run(language.Name, func(t *testing.T) {
			t.Parallel()
			operations, err := conformance.NewOperations()
			if err != nil {
				t.Fatal(err)
			}
			operations.Check(t, language.Name, false)
			s := startServer(t, operations.Observe)
			s.Deploy(t, language.Name)
			deployed := newRunners(t, s)
			conformance.Check(t, deployed, language, cases)
			checkProtocol(t, deployed)
		})
	}
}

type runners struct {
	server   *server
	deployed map[string]conformance.Workload
	start    map[string]func() (*runner, error)
}

func newRunners(t *testing.T, s *server) *runners {
	t.Helper()
	r := &runners{server: s, deployed: s.Workloads(t, conformance.AppName), start: map[string]func() (*runner, error){}}
	for name := range r.deployed {
		r.start[name] = sync.OnceValues(func() (*runner, error) { return startRunner(t, s.Client, r.spec(t, name), r.source(t, name)) })
	}
	return r
}

func (r *runners) spec(t *testing.T, workload string) apitypes.WorkloadSpec {
	t.Helper()
	var spec apitypes.WorkloadSpec
	if err := json.Unmarshal(r.deployed[workload].Spec, &spec); err != nil {
		t.Fatal(err)
	}
	return spec
}

func (r *runners) source(t *testing.T, workload string) string {
	t.Helper()
	directory := t.TempDir()
	if err := r.server.unpack(t.Context(), r.spec(t, workload).Source.Sha256, directory); err != nil {
		t.Fatal(err)
	}
	return directory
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

func (r *runners) Call(ctx context.Context, t *testing.T, call conformance.Call) conformance.Outcome {
	t.Helper()
	started, err := r.runner(call.Workload)
	if refused, ok := errors.AsType[*loadError](err); ok {
		return conformance.Outcome{Failure: &apitypes.TaskFailure{Kind: apitypes.FailureKindLoadError, Message: refused.Error()}}
	}
	if err != nil {
		t.Fatal(err)
	}
	return started.call(ctx, t, call.Input)
}

func (r *runners) URL(t *testing.T, workload string) string {
	t.Helper()
	r.started(t, workload)
	return "http://" + workload
}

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
	for {
		resp, err := n.next.RoundTrip(req)
		if err != nil {
			return nil, err
		}
		if resp.Header.Get(supervisor.BusyHeader) == "" {
			resp.Header.Set("X-Request-Id", id)
			return resp, nil
		}
		if err := resp.Body.Close(); err != nil {
			return nil, err
		}
		if req.GetBody != nil {
			if req.Body, err = req.GetBody(); err != nil {
				return nil, err
			}
		}
		select {
		case <-time.After(5 * time.Millisecond):
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	}
}

func (r *runners) Header() http.Header { return http.Header{} }

func (r *runners) API() conformance.Client { return r.server.Client }

func (r *runners) RequestOutput(t *testing.T, workload, request string) conformance.Output {
	t.Helper()
	return r.started(t, workload).written(request)
}

type containerAPI struct {
	hostproto.UnimplementedContainerTrafficServer
	api conformance.Client
}

type runner struct {
	hostproto.UnimplementedContainerLinkServer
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
	slots := pick.Or(spec.Concurrency, 1)
	if spec.Http != nil {
		slots = pick.Or(spec.Http.Workers, slots)
	}
	r := &runner{
		spec: spec, http: filepath.Join(sockets, "http.sock"), slots: make(chan struct{}, slots),
		commands: make(chan *hostproto.SupervisorCommand, slots+1), ready: make(chan struct{}), failed: make(chan *hostproto.RunnerError, 1),
		finished: map[string]chan *hostproto.AttemptFinished{}, output: map[string]*conformance.Output{},
	}
	function, err := hostsession.FunctionWorkload(spec, slots)
	if err != nil {
		return nil, err
	}
	configure := &hostproto.Configure{
		Handler: function.GetHandler(), Slots: function.GetSlots(), InProcess: function.GetInProcess(), RunnerCommand: function.GetRunnerCommand(),
		Hooks: function.GetHooks(), WorkingDirectory: directory,
	}
	if http := hostsession.HTTPServing(spec); http != nil {
		configure.Http, configure.HttpSocket = http, r.http
	}
	r.commands <- &hostproto.SupervisorCommand{Body: &hostproto.SupervisorCommand_Configure{Configure: configure}}

	link, traffic := filepath.Join(sockets, "link.sock"), filepath.Join(sockets, "traffic.sock")
	if err := serveSocket(t, link, func(s *grpc.Server) { hostproto.RegisterContainerLinkServer(s, r) }); err != nil {
		return nil, err
	}
	if err := serveSocket(t, traffic, func(s *grpc.Server) { hostproto.RegisterContainerTrafficServer(s, &containerAPI{api: api}) }); err != nil {
		return nil, err
	}

	container := exec.CommandContext(context.Background(), supervisorPath)
	container.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + sockets, "HOSTNAME=conformance", "CONTAINER_ID=" + uuid.NewString(), "LAZYCLOUD_WORKSPACE=ws",
		supervisor.SocketEnv + "=" + link, supervisor.TrafficSocketEnv + "=" + traffic, supervisor.APISocketEnv + "=" + filepath.Join(sockets, "api.sock"),
	}
	var log bytes.Buffer
	container.Stderr = &log
	if err := container.Start(); err != nil {
		return nil, fmt.Errorf("start the supervisor: %w", err)
	}
	exited := make(chan struct{})
	go func() { _ = container.Wait(); close(exited) }()
	t.Cleanup(func() { _ = container.Process.Signal(syscall.SIGTERM); <-exited })
	ctx, cancel := context.WithTimeout(t.Context(), testkit.WaitLimit)
	defer cancel()
	select {
	case <-r.ready:
		return r, nil
	case <-ctx.Done():
		return nil, errors.New("the runner neither loaded its handler nor failed to")
	case failure := <-r.failed:
		return nil, &loadError{failure}
	case <-exited:
		return nil, fmt.Errorf("the supervisor ended: %s", &log)
	}
}

func serveSocket(t *testing.T, socket string, register func(*grpc.Server)) error {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", socket)
	if err != nil {
		return fmt.Errorf("listen as the host: %w", err)
	}
	server := grpc.NewServer()
	register(server)
	var serving sync.WaitGroup
	serving.Go(func() { _ = server.Serve(listener) })
	t.Cleanup(func() { server.Stop(); serving.Wait() })
	return nil
}

type loadError struct{ *hostproto.RunnerError }

func (e *loadError) Error() string {
	return fmt.Sprintf("%s: %s: %s", e.GetType(), e.GetMessage(), e.GetTraceback())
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

func (c *containerAPI) API(stream hostproto.ContainerTraffic_APIServer) error {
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
	req, err := http.NewRequestWithContext(stream.Context(), head.GetMethod(), c.api.Endpoint+head.GetTarget(), body)
	if err != nil {
		return err
	}
	hostproto.HeadersIn(req.Header, head.GetHeaders())
	req.Header.Set("Authorization", c.api.Header().Get("Authorization"))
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

func (r *runner) call(ctx context.Context, t *testing.T, input json.RawMessage) conformance.Outcome {
	t.Helper()
	select {
	case r.slots <- struct{}{}:
	case <-ctx.Done():
		t.Fatal("the calls before this one did not finish")
	}
	defer func() { <-r.slots }()
	task, policy := uuid.NewString(), execution.RetryPolicyOf(r.spec)
	var outcome conformance.Outcome
	for number := 1; ; number++ {
		attempt := uuid.NewString()
		finished := make(chan *hostproto.AttemptFinished, 1)
		r.mu.Lock()
		r.finished[attempt] = finished
		r.mu.Unlock()
		r.commands <- &hostproto.SupervisorCommand{Body: &hostproto.SupervisorCommand_Run{Run: &hostproto.RunAttempt{
			TaskId: task, RootTaskId: task, AttemptId: attempt, Input: input, AttemptNumber: int32(number), MaxAttempts: int32(policy.MaxAttempts),
			RetryOnError: policy.Retries(execution.FailureUserError, number, policy.MaxAttempts),
			Deadline:     timestamppb.New(time.Now().Add(time.Duration(pick.Or(r.spec.TimeoutSeconds, 3600)) * time.Second)),
		}}}
		var end *hostproto.AttemptFinished
		select {
		case end = <-finished:
		case <-ctx.Done():
			t.Fatal("the attempt did not finish")
		}
		written := r.written(attempt)
		outcome.Output.Stdout = append(outcome.Output.Stdout, written.Stdout...)
		outcome.Output.Stderr = append(outcome.Output.Stderr, written.Stderr...)
		if end.GetFailure() == nil {
			outcome.Result, outcome.Failure = end.GetSuccess().GetResult(), nil
			return outcome
		}
		failure, known := hostsession.FailureIn(end.GetFailure())
		if !known {
			t.Fatalf("the attempt failed with %v", end.GetFailure())
		}
		outcome.Failure = &apitypes.TaskFailure{
			Kind: apitypes.FailureKind(failure.Kind), Type: &failure.Type, Message: failure.Message, Traceback: &failure.Traceback,
		}
		if end.GetFailure().GetFinal() || !policy.Retries(failure.Kind, number, policy.MaxAttempts) {
			return outcome
		}
	}
}
