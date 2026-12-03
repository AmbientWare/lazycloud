package agent

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/timestamppb"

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

type grantRecorder struct {
	imagefsproto.UnimplementedLayerSourcesServer
	granted chan string
}

func (g grantRecorder) Grant(_ context.Context, r *imagefsproto.GrantRequest) (*imagefsproto.GrantResponse, error) {
	for _, l := range r.GetLayers() {
		g.granted <- l.GetDiffId()
	}
	return &imagefsproto.GrantResponse{}, nil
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

	layer := testDigest()
	l.refresh([]*imagefsproto.LayerGrant{layerGrant(layer, time.Now().Add(time.Hour))})
	testkit.Eventually(t, "the refresh is tried", func() bool { return failed.N() > 0 })

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	recorder := grantRecorder{granted: make(chan string, 8)}
	server := grpc.NewServer()
	imagefsproto.RegisterLayerSourcesServer(server, recorder)
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = server.Serve(listener)
	}()
	t.Cleanup(func() { server.Stop(); <-served })
	select {
	case got := <-recorder.granted:
		if got != layer {
			t.Fatalf("the snapshotter was granted %s, want the refreshed %s", got, layer)
		}
	case <-time.After(testkit.WaitLimit):
		t.Fatal("the refresh never reached the snapshotter once it served")
	}
}
