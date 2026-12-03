//go:build hostruntime

package agent

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/uuid"
	"github.com/moby/moby/client"
	"google.golang.org/grpc"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs/imagefstest"
	"github.com/AmbientWare/lazycloud/internal/storage/storagetest"
	"github.com/AmbientWare/lazycloud/internal/supervisor/supervisortest"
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
	supervisorBinary string
	copies           = map[string]string{}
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
	dir, err := os.MkdirTemp("", "lcsupbin")
	if err != nil {
		panic(err)
	}
	if supervisorBinary, err = supervisortest.Build(context.Background(), dir); err != nil {
		panic(err)
	}
	registry, stopRegistry, err := imagefstest.StartRegistry(context.Background())
	if err != nil {
		panic(err)
	}
	for _, image := range append(slices.Clone(lazyImages), ungrantedImage) {
		if copies[image], err = imagefstest.Push(context.Background(), registry, image, testPlatform); err != nil {
			stopRegistry()
			panic(err)
		}
	}
	store, removeStore, err := storagetest.Open(context.Background())
	if err != nil {
		stopRegistry()
		panic(err)
	}
	layerBucket = store.LayerBucket
	if err := convertLazyImages(context.Background(), store.Endpoint, store.Region, store.LayerBucket, store.AccessKeyID, store.SecretAccessKey); err != nil {
		_ = removeStore(context.Background())
		stopRegistry()
		panic(err)
	}
	code := m.Run()
	for _, image := range copies {
		out, err := exec.CommandContext(context.Background(), "docker", "image", "rm", "-f", image).CombinedOutput()
		if exec.CommandContext(context.Background(), "docker", "image", "inspect", image).Run() == nil {
			fmt.Fprintf(os.Stderr, "remove %s: %v: %s\n", image, err, out)
			code = max(code, 1)
		}
	}
	if err := removeStore(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, "remove the test buckets:", err)
		code = max(code, 1)
	}
	stopRegistry()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func platformImage(reference string) *hostproto.PlatformImage {
	return &hostproto.PlatformImage{Reference: reference, Image: copies[reference], Platform: "linux/" + runtime.GOARCH, Layers: imageLayers[reference]}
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
}

type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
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
	if _, err := docker.Ping(t.Context(), client.PingOptions{}); err != nil {
		t.Fatalf("docker is required for agent tests: %v", err)
	}
	e := &env{t: t, id: "agent-test-" + uuid.NewString()[:8], server: newHostServer(), docker: docker, logs: &lockedLog{}}
	e.server.answerPlatform = func(named []string) []*hostproto.PlatformImage {
		var platform []*hostproto.PlatformImage
		for _, ref := range named {
			platform = append(platform, platformImage(ref))
		}
		return platform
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

func (e *env) removeContainers() {
	ctx := context.Background()
	list, err := e.docker.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: client.Filters{}.Add("label", "lazycloud.agent="+e.id)})
	if err != nil {
		e.t.Errorf("list test containers: %v", err)
		return
	}
	for _, c := range list.Items {
		if _, err := e.docker.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true}); err != nil && !cerrdefs.IsNotFound(err) && !cerrdefs.IsConflict(err) {
			e.t.Errorf("remove test container: %v", err)
		}
	}
}

func (e *env) containers() int {
	list, err := e.docker.ContainerList(context.Background(), client.ContainerListOptions{All: true, Filters: client.Filters{}.Add("label", "lazycloud.agent="+e.id)})
	if err != nil {
		e.t.Fatal(err)
	}
	return len(list.Items)
}

type runningAgent struct {
	t      *testing.T
	cancel context.CancelFunc
	done   chan error
}

func (e *env) startAgent(configure ...func(*Config)) *runningAgent {
	e.t.Helper()
	runtimeDir, err := filepath.Abs("../supervisor/testdata/runtime")
	if err != nil {
		e.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	a := &runningAgent{t: e.t, cancel: cancel, done: make(chan error, 1)}
	cfg := Config{
		Server:          e.address,
		ServerPlaintext: true,
		StateDir:        e.stateDir,
		SocketDir:       filepath.Join(e.stateDir, "s"),
		JoinToken:       e.server.joinToken,
		RuntimeDir:      runtimeDir,
		SupervisorPath:  supervisorBinary,
		OCIRuntime:      imagefstest.OCIRuntime(),
		GeeseFSPath:     e.geesefs,
		TrustBundle:     HostTrustBundle(),
		BuildNetwork:    "host",
		Limits:          Limits{CPUMillis: testHostCPUMillis, MemoryBytes: testHostMemoryBytes},
		Labels:          map[string]string{"lazycloud.agent": e.id},
		Version:         "test",
		MetricsInterval: e.metricsInterval,
		CommitAfter:     time.Second,
		Logger:          slog.New(slog.NewTextHandler(io.MultiWriter(os.Stderr, e.logs), &slog.HandlerOptions{Level: slog.LevelInfo})),
	}
	for _, fn := range configure {
		fn(&cfg)
	}
	go func() { a.done <- Run(ctx, cfg) }()
	e.t.Cleanup(a.stop)
	e.running = a
	return a
}

func (a *runningAgent) stop() {
	a.t.Helper()
	a.cancel()
	select {
	case <-a.done:
	case <-time.After(testkit.WaitLimit):
		a.t.Fatal("agent did not stop")
	}
	a.done <- nil
}

func (a *runningAgent) exited(t *testing.T) error {
	t.Helper()
	select {
	case err := <-a.done:
		a.done <- nil
		return err
	case <-time.After(testkit.WaitLimit):
		t.Fatal("agent did not exit")
		return nil
	}
}

func (e *env) agentExit() <-chan error {
	if e.running == nil {
		return nil
	}
	return e.running.done
}

func (e *env) failExited(err error, waiting string) {
	e.running.done <- err
	e.t.Fatalf("agent exited before %s: %v", waiting, err)
}

func (e *env) enrollment() *hostproto.EnrollRequest {
	e.t.Helper()
	select {
	case r := <-e.server.enrolls:
		return r
	case err := <-e.agentExit():
		e.failExited(err, "enrolling")
		return nil
	case <-time.After(testkit.WaitLimit):
		e.t.Fatal("agent did not enroll")
		return nil
	}
}

func (e *env) session() *serverSession {
	e.t.Helper()
	select {
	case s := <-e.server.sessions:
		return s
	case err := <-e.agentExit():
		e.failExited(err, "opening a session")
		return nil
	case <-time.After(testkit.WaitLimit):
		e.t.Fatal("agent did not open a session")
		return nil
	}
}

// phase waits for container's report in phase. An exit an earlier wait took
// off the session counts: phase answers from it, as a report holding only
// the exit.
func (s *serverSession) phase(t *testing.T, container string, phase hostproto.ContainerPhase) *hostproto.ContainerReport {
	t.Helper()
	var report *hostproto.ContainerReport
	if exit, ok := s.exits[container]; ok {
		report = &hostproto.ContainerReport{ContainerId: container, Phase: exited, Exit: exit}
	} else {
		report = s.until(t, func(m *hostproto.HostMessage) bool {
			r := m.GetContainer()
			return r.GetContainerId() == container && (r.GetPhase() == phase || r.GetPhase() == exited)
		}).GetContainer()
	}
	if report.GetPhase() != phase {
		t.Fatalf("container %s exited before %v: %v", container, phase, report.GetExit())
	}
	return report
}

func (s *serverSession) adoptedReady(t *testing.T, container string) {
	t.Helper()
	for _, r := range s.hello.GetContainers() {
		if r.GetContainerId() == container && r.GetPhase() == hostproto.ContainerPhase_CONTAINER_PHASE_READY {
			return
		}
	}
	s.phase(t, container, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
}

func (e *env) startCommand(handler string, slots int32) *hostproto.ServerMessage {
	return &hostproto.ServerMessage{CommandId: uuid.NewString(), Body: &hostproto.ServerMessage_Start{Start: &hostproto.StartContainer{
		ContainerId:   uuid.NewString(),
		Image:         copies[testImage],
		Layers:        imageLayers[testImage],
		PythonVersion: "3.12",
		Source:        e.source,
		Resources:     &hostproto.Resources{CpuMillis: 1000, MemoryBytes: 256 << 20},
		Function:      &hostproto.FunctionWorkload{Handler: handler, Slots: slots},
	}}}
}

func stopCommand(container string, grace int32) *hostproto.ServerMessage {
	return &hostproto.ServerMessage{CommandId: uuid.NewString(), Body: &hostproto.ServerMessage_Stop{Stop: &hostproto.StopContainer{
		ContainerId: container, GraceSeconds: grace,
	}}}
}

func cancelCommand(container, attempt string) *hostproto.ServerMessage {
	return &hostproto.ServerMessage{CommandId: uuid.NewString(), Body: &hostproto.ServerMessage_Cancel{Cancel: &hostproto.CancelAttempt{
		ContainerId: container, AttemptId: attempt,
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

func (e *env) completion(attempt string) *hostproto.CompleteTaskRequest {
	e.t.Helper()
	deadline := time.After(testkit.WaitLimit)
	for {
		select {
		case r := <-e.server.completions:
			if r.GetAttemptId() == attempt {
				return r
			}
			e.t.Fatalf("unexpected completion for %s while waiting for %s: %v", r.GetAttemptId(), attempt, r)
		case <-deadline:
			e.t.Fatalf("no completion for %s", attempt)
			return nil
		}
	}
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
