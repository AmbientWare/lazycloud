package agent

import (
	"context"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs"
	"github.com/AmbientWare/lazycloud/internal/imagefs/imagefsproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs/imagefstest"
	"github.com/AmbientWare/lazycloud/internal/imagefs/layersource"
	"github.com/AmbientWare/lazycloud/internal/imagefs/snapshotter"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func serveSnapshotter(t *testing.T, socket string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ready, done := make(chan struct{}), make(chan error, 1)
	cfg := snapshotter.Config{
		Root: filepath.Join(filepath.Dir(socket), "root"), CacheDir: filepath.Join(filepath.Dir(socket), "cache"), CacheBytes: 64 << 20, Fetches: 4,
		VolumeAddr: "127.0.0.1:0", HTTP: http.DefaultClient, Logger: slog.New(slog.DiscardHandler),
	}
	go func() { done <- snapshotter.Serve(ctx, cfg, socket, func() { close(ready) }) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
}

func dialSnapshotter(t *testing.T) (string, *layersource.Client) {
	t.Helper()
	socket := filepath.Join(testkit.ShortDir(t), "s.sock")
	client, err := layersource.Dial(socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return socket, client
}

func testLayerSources(t *testing.T) (*layerSources, *layersource.Client) {
	t.Helper()
	socket, client := dialSnapshotter(t)
	serveSnapshotter(t, socket)
	return newLayerSources(client), client
}

func layerGrant(diffID string, at time.Time) *imagefsproto.LayerGrant {
	return &imagefsproto.LayerGrant{
		DiffId: diffID, IndexUrl: "http://store/" + diffID + "/index", DataUrl: "http://store/" + diffID + "/data",
		ExpiresAt: timestamppb.New(at),
	}
}

func testDigest() string {
	return "sha256:" + strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
}

func startingWith(layers ...string) *hostproto.StartContainer {
	spec := &hostproto.StartContainer{RecordTrace: true, Prefetch: &hostproto.ImageTrace{Reads: []*imagefsproto.FrameRead{{}}}}
	for _, l := range layers {
		spec.Layers = append(spec.Layers, layerGrant(l, time.Now().Add(time.Hour)))
	}
	return spec
}

func traceRunning(t *testing.T, client *layersource.Client, name string) (running, complete bool) {
	t.Helper()
	_, complete, err := client.EndTrace(t.Context(), name)
	if status.Code(err) == codes.NotFound {
		return false, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return true, complete
}

func TestSharedStartsReportNoTrace(t *testing.T) {
	t.Parallel()
	l, client := testLayerSources(t)
	log := slog.New(slog.DiscardHandler)
	base := testDigest()
	exit := func(container string) {
		l.release(t.Context(), log, container)
		l.await(t.Context(), log, container, make(chan struct{}))
	}

	if tracing, err := l.start(t.Context(), log, "c1", startingWith(base, testDigest())); err != nil || tracing != startupTraced {
		t.Fatalf("the first start traces %v: %v", tracing, err)
	}
	if tracing, err := l.start(t.Context(), log, "c2", startingWith(base, testDigest())); err != nil || tracing != startupUntraced {
		t.Fatalf("a start sharing a live start's layer traces %v: %v", tracing, err)
	}
	if running, complete := traceRunning(t, client, "c1"); !running || complete {
		t.Fatalf("the first start's trace runs %v, complete %v, after a start shared its layer", running, complete)
	}
	l.release(t.Context(), log, "c2")

	if tracing, err := l.start(t.Context(), log, "ends", startingWith(testDigest())); err != nil || tracing != startupTraced {
		t.Fatalf("a start alone on its layers traces %v: %v", tracing, err)
	}
	exit("ends")
	if running, _ := traceRunning(t, client, "ends"); running {
		t.Fatal("an ended start left its trace running")
	}

	if _, err := l.start(t.Context(), log, "alone", startingWith(testDigest())); err != nil {
		t.Fatal(err)
	}
	if running, complete := traceRunning(t, client, "alone"); !running || !complete {
		t.Fatalf("a start alone on its layers traced %v, complete %v", running, complete)
	}

	exit("c1")
	traced := startingWith(base, testDigest())

	l.begin("a", layersOf(traced.GetLayers()))
	if err := client.Grant(t.Context(), "a", traced.GetLayers()); err != nil {
		t.Fatal(err)
	}
	if _, err := l.start(t.Context(), log, "b", startingWith(base)); err != nil {
		t.Fatal(err)
	}
	if err := client.StartTrace(t.Context(), "a", layersOf(traced.GetLayers())); err != nil {
		t.Fatal(err)
	}
	if running, complete := traceRunning(t, client, "a"); !running || !complete {
		t.Fatalf("the snapshotter's trace runs %v, complete %v", running, complete)
	}
	shared := func(container string) bool {
		l.smu.Lock()
		defer l.smu.Unlock()
		return l.startups[container].shared
	}
	if !shared("a") {
		t.Fatal("a start a later start shared before its trace began is not marked shared")
	}

	l.release(t.Context(), log, "a")
	l.release(t.Context(), log, "b")
	l.begin("c", []imagefs.Digest{imagefs.Digest(base)})
	if err := l.grant(t.Context(), "platform:builder", []*imagefsproto.LayerGrant{layerGrant(base, time.Now().Add(time.Hour))}); err != nil {
		t.Fatal(err)
	}
	if !shared("c") {
		t.Fatal("a start whose layer a platform image was granted is not marked shared")
	}
}

func TestStartupTracesEndWithinTheWindow(t *testing.T) {
	t.Parallel()
	l, client := testLayerSources(t)
	log := slog.New(slog.DiscardHandler)
	never := make(chan struct{})

	if tracing, err := l.start(t.Context(), log, "idle", startingWith(testDigest())); err != nil || tracing != startupTraced {
		t.Fatalf("the start traces %v: %v", tracing, err)
	}
	const left = 300 * time.Millisecond
	l.smu.Lock()
	l.startups["idle"].began = time.Now().Add(left - traceWindow)
	l.smu.Unlock()
	began := time.Now()
	l.await(t.Context(), log, "idle", never)
	if waited := time.Since(began); waited < left-50*time.Millisecond || waited > left+5*time.Second {
		t.Fatalf("an idle container's trace ended after %s with %s of its window left", waited, left)
	}
	if running, _ := traceRunning(t, client, "idle"); running {
		t.Fatal("the trace still ran after its window")
	}

	if _, err := l.start(t.Context(), log, "serves", startingWith(testDigest())); err != nil {
		t.Fatal(err)
	}
	served := make(chan struct{})
	time.AfterFunc(left, func() { close(served) })
	began = time.Now()
	l.await(t.Context(), log, "serves", served)
	if waited := time.Since(began); waited < left-50*time.Millisecond || waited > left+5*time.Second {
		t.Fatalf("a trace ended %s after its start, %s before the container first served", waited, left)
	}
	if running, _ := traceRunning(t, client, "serves"); running {
		t.Fatal("the trace still ran after the container first served")
	}

	if _, err := l.start(t.Context(), log, "exits", startingWith(testDigest())); err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(50*time.Millisecond, func() { l.release(context.Background(), log, "exits") })
	began = time.Now()
	if trace := l.await(t.Context(), log, "exits", never); trace != nil || time.Since(began) > 5*time.Second {
		t.Fatalf("an exited container reported %v after %s", trace, time.Since(began))
	}
}

func TestRefreshesOutlastTheSnapshotter(t *testing.T) {
	t.Parallel()
	socket, client := dialSnapshotter(t)
	l := newLayerSources(client)
	ctx, cancel := context.WithCancel(t.Context())
	looped := make(chan struct{})
	failed := &imagefstest.LogCount{Message: "refreshing layer grants failed; retrying"}
	go func() {
		defer close(looped)
		l.refreshLoop(ctx, slog.New(failed))
	}()
	t.Cleanup(func() { cancel(); <-looped })
	pending := func() int {
		l.mu.Lock()
		defer l.mu.Unlock()
		return len(l.pending)
	}

	l.refresh([]*imagefsproto.LayerGrant{layerGrant(testDigest(), time.Now().Add(time.Hour))})
	testkit.Eventually(t, "the refresh is tried", func() bool { return failed.N() > 0 })
	if pending() != 1 {
		t.Fatal("a refresh the snapshotter could not take was dropped")
	}
	serveSnapshotter(t, socket)
	testkit.Eventually(t, "the refresh reaches the snapshotter once it serves", func() bool { return pending() == 0 })

	refused := startingWith(testDigest())
	refused.Layers[0].IndexUrl = "ftp://store/index"
	if _, err := l.start(t.Context(), slog.New(slog.DiscardHandler), "refused", refused); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a start with grants the snapshotter refuses gave %v", err)
	}
}
