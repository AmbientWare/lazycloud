//go:build hostruntime

package agent

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/uuid"
	"github.com/moby/moby/client"
	"google.golang.org/grpc"

	"github.com/AmbientWare/lazycloud/internal/agent/agenttest"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs/imagefsproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs/imagefstest"
	"github.com/AmbientWare/lazycloud/internal/platformimages"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

const (
	// The smallest CI machine has one core and under 8 GiB.
	testHostCPUMillis   = 1000
	testHostMemoryBytes = 4 << 30
	testImage           = "docker.io/library/python:3.12-slim@sha256:a6e34c598f2467ed0e9a8d349809fcd8b5c603269512df273a0bb1784edc11b1"
	alpineImage         = "docker.io/library/python:3.12-alpine@sha256:1b668429b3511ab407d8e00648891631b0b1a4d7e15e3ca70f38ab5b91ad4ab4"
	ungrantedImage      = "docker.io/library/python:3.11-alpine@sha256:d9368b3a5ac59afea7b5d4f2e2aea0941dbf9fdee9c369c5bec00b98244bc929"
)

var (
	suite    *agenttest.Suite
	fixtures *agenttest.Images
)

var testPlatform = v1.Platform{OS: "linux", Architecture: runtime.GOARCH}

func startTestRegistry(t *testing.T) string {
	t.Helper()
	address, stop, err := imagefstest.StartRegistry(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	return address
}

func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

func runTests(m *testing.M) int {
	ctx := context.Background()
	if err := fitsTestLimits(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "agent tests cannot run on this machine:", err)
		return 1
	}
	var err error
	if suite, err = agenttest.StartSuite(ctx, "../.."); err != nil {
		fmt.Fprintln(os.Stderr, "agent tests cannot run on this machine:", err)
		return 1
	}
	fixtures = agenttest.NewImages(ctx, testPlatform)
	code := m.Run()
	if err := errors.Join(fixtures.Close(ctx), suite.Close()); err != nil {
		fmt.Fprintln(os.Stderr, "agent tests left fixtures behind:", err)
		code = max(code, 1)
	}
	return code
}

func fitsTestLimits(ctx context.Context) error {
	machine, err := detect(ctx)
	if err != nil {
		return err
	}
	if failed := resolveOffer(machine, Limits{CPUMillis: testHostCPUMillis, MemoryBytes: testHostMemoryBytes}).failed(); len(failed) > 0 {
		return errors.New(describeChecks(failed))
	}
	return nil
}

func copyOf(t testing.TB, reference string) string {
	t.Helper()
	copied, err := fixtures.Copy(reference)
	if err != nil {
		t.Fatal(err)
	}
	return copied
}

func grantsOf(t testing.TB, reference string) []*imagefsproto.LayerGrant {
	t.Helper()
	layers, err := fixtures.Layers(reference)
	if err != nil {
		t.Fatal(err)
	}
	return layers
}

func platformImage(t testing.TB, reference string) *hostproto.PlatformImage {
	t.Helper()
	return &hostproto.PlatformImage{Reference: reference, Image: copyOf(t, reference), Platform: "linux/" + runtime.GOARCH, Layers: grantsOf(t, reference)}
}

func withImage(t testing.TB, start *hostproto.ServerMessage, image string) *hostproto.ServerMessage {
	t.Helper()
	start.GetStart().Image = copyOf(t, image)
	start.GetStart().Layers = grantsOf(t, image)
	return start
}

type env struct {
	t               *testing.T
	id              string
	server          *hostServer
	grpc            *grpc.Server
	address         string
	stateDir        string
	docker          *client.Client
	source          *hostproto.Source
	metricsInterval time.Duration
	geesefs         string
	running         *runningAgent
	logs            *lockedLog

	takenEnrollments, takenSessions int
}

type lockedLog struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	wakeWaits func()
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	n, err := l.buf.Write(p)
	l.mu.Unlock()
	l.wakeWaits()
	return n, err
}

func (e *env) logged(words ...string) string {
	e.logs.mu.Lock()
	defer e.logs.mu.Unlock()
	for line := range strings.Lines(e.logs.buf.String()) {
		if !slices.ContainsFunc(words, func(w string) bool { return !strings.Contains(line, w) }) {
			return strings.TrimSpace(line)
		}
	}
	return ""
}

func newEnv(t *testing.T) *env {
	t.Helper()
	docker, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	server := newHostServer()
	e := &env{t: t, id: "agent-test-" + uuid.NewString()[:8], server: server, docker: docker, logs: &lockedLog{wakeWaits: server.view.wake}}
	var platform []*hostproto.PlatformImage
	for _, reference := range platformimages.All() {
		platform = append(platform, platformImage(t, reference))
	}
	e.server.answerPlatform = func(named []string) []*hostproto.PlatformImage {
		return slices.DeleteFunc(slices.Clone(platform), func(image *hostproto.PlatformImage) bool {
			return !slices.Contains(named, image.GetReference())
		})
	}
	e.grpc, e.address = e.server.serve(t, "127.0.0.1:0")
	e.stateDir = testkit.ShortDir(t)
	e.source = serveSource(t, "../supervisor/testdata/workspace")
	t.Cleanup(func() {
		e.grpc.Stop()
		e.removeContainers()
		_ = docker.Close()
	})
	t.Cleanup(func() {
		if t.Failed() {
			e.dumpMounts()
		}
	})
	return e
}

func (e *env) label() string { return imagefstest.Label + "=" + e.id }

func (e *env) removeContainers() {
	ctx := context.Background()
	if err := agenttest.RemoveContainers(ctx, e.docker, e.label(), e.stateDir); err != nil {
		e.t.Error(err)
	}
	v := newVolumes(&Agent{identity: identity{HostID: e.server.hostID}})
	defer v.close()
	sliced, err := v.hostSlices(ctx)
	if err != nil {
		e.t.Errorf("list slices: %v", err)
		return
	}
	if err := v.stopSlices(ctx, sliced...); err != nil {
		e.t.Errorf("stop slices: %v", err)
	}
}

func (e *env) containers() int {
	list, err := e.docker.ContainerList(context.Background(), client.ContainerListOptions{All: true, Filters: client.Filters{}.Add("label", e.label())})
	if err != nil {
		e.t.Fatal(err)
	}
	return len(list.Items)
}

type runningAgent struct {
	t      *testing.T
	cancel context.CancelFunc
	run    *agentRun
}

func (e *env) startAgent(configure ...func(*Config)) *runningAgent {
	e.t.Helper()
	runtimeDir, err := filepath.Abs("../supervisor/testdata/runtime")
	if err != nil {
		e.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	a := &runningAgent{t: e.t, cancel: cancel, run: &agentRun{done: make(chan struct{})}}
	cfg := Config{
		Server:          e.address,
		ServerPlaintext: true,
		StateDir:        e.stateDir,
		SocketDir:       filepath.Join(e.stateDir, "s"),
		JoinToken:       e.server.joinToken,
		RuntimeDir:      runtimeDir,
		SupervisorPath:  suite.Supervisor,
		OCIRuntime:      imagefstest.OCIRuntime(),
		GeeseFSPath:     e.geesefs,
		TrustBundle:     HostTrustBundle(),
		BuildNetwork:    "host",
		Limits:          Limits{CPUMillis: testHostCPUMillis, MemoryBytes: testHostMemoryBytes},
		Labels:          map[string]string{imagefstest.Label: e.id},
		Version:         "test",
		MetricsInterval: e.metricsInterval,
		CommitAfter:     time.Second,
		Logger:          slog.New(slog.NewTextHandler(io.MultiWriter(os.Stderr, e.logs), &slog.HandlerOptions{Level: slog.LevelInfo})),
	}
	for _, fn := range configure {
		fn(&cfg)
	}
	e.server.view.failWaitsWhenExited(a.run)
	go func() {
		a.run.err = Run(ctx, cfg)
		close(a.run.done)
	}()
	e.t.Cleanup(a.stop)
	e.running = a
	return a
}

func (a *runningAgent) stop() {
	a.t.Helper()
	a.cancel()
	a.wait(a.t)
}

func (a *runningAgent) wait(t *testing.T) {
	t.Helper()
	select {
	case <-a.run.done:
	case <-time.After(testkit.WaitLimit):
		t.Fatal("the agent did not exit")
	}
}

func (a *runningAgent) exited(t *testing.T) error {
	t.Helper()
	a.wait(t)
	return a.run.err
}

func (e *env) enrollment() *hostproto.EnrollRequest {
	e.t.Helper()
	view := e.server.view
	var enroll *hostproto.EnrollRequest
	view.await(e.t, "the agent's enrollment", func() bool {
		if len(view.enrollments) <= e.takenEnrollments {
			return false
		}
		enroll = view.enrollments[e.takenEnrollments]
		return true
	})
	e.takenEnrollments++
	return enroll
}

func (e *env) session() *serverSession {
	e.t.Helper()
	view := e.server.view
	var session *serverSession
	view.await(e.t, "the agent's next session", func() bool {
		if len(view.sessions) <= e.takenSessions {
			return false
		}
		session = view.sessions[e.takenSessions]
		return true
	})
	e.takenSessions++
	return session
}

func (e *env) startCommand(handler string, slots int32) *hostproto.ServerMessage {
	return &hostproto.ServerMessage{CommandId: uuid.NewString(), Body: &hostproto.ServerMessage_Start{Start: &hostproto.StartContainer{
		ContainerId:   uuid.NewString(),
		Image:         copyOf(e.t, testImage),
		Layers:        grantsOf(e.t, testImage),
		PythonVersion: new("3.12"),
		Source:        e.source,
		Resources:     &hostproto.Resources{CpuMillis: 1000, MemoryBytes: 256 << 20},
		Function:      &hostproto.FunctionWorkload{Handler: handler, Slots: slots, RunnerCommand: []string{"python3", "-m", "runner"}},
	}}}
}

func stopCommand(container string, grace int32) *hostproto.ServerMessage {
	return &hostproto.ServerMessage{CommandId: uuid.NewString(), Body: &hostproto.ServerMessage_Stop{Stop: &hostproto.StopContainer{
		ContainerId: container, GraceSeconds: grace,
	}}}
}

func (e *env) task(container, input string) string {
	attempt := uuid.NewString()
	e.server.enqueue(container, &hostproto.ClaimedTask{
		TaskId: uuid.NewString(), AttemptId: attempt, AttemptNumber: 1,
		InputEncoding: hostproto.PayloadEncoding_PAYLOAD_ENCODING_JSON, Input: []byte(input),
	})
	return attempt
}

func cancelCommand(container, attempt string) *hostproto.ServerMessage {
	return &hostproto.ServerMessage{CommandId: uuid.NewString(), Body: &hostproto.ServerMessage_Cancel{Cancel: &hostproto.CancelAttempt{
		ContainerId: container, AttemptId: attempt,
	}}}
}

func (e *env) completion(attempt string) *hostproto.CompleteTaskRequest {
	e.t.Helper()
	view := e.server.view
	return awaited(e.t, view.await, "the outcome of attempt "+attempt, func() *hostproto.CompleteTaskRequest { return view.completions[attempt] })
}

func serveSource(t *testing.T, dir string) *hostproto.Source {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		name, _ := filepath.Rel(dir, path)
		f, err := w.Create(filepath.ToSlash(name))
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		_, err = f.Write(data)
		return err
	})
	if err == nil {
		err = w.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	archive := buf.Bytes()
	sum := sha256.Sum256(archive)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(archive)
	}))
	t.Cleanup(server.Close)
	return &hostproto.Source{Sha256: hex.EncodeToString(sum[:]), Url: server.URL + "/source.zip"}
}
