//go:build hostruntime

package diskengine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"go.opentelemetry.io/otel/trace/noop"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs/imagefsproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs/layersource"
	"github.com/AmbientWare/lazycloud/internal/imagefs/snapshotter"
	"github.com/AmbientWare/lazycloud/internal/storage/storagetest"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func frameCount(t *testing.T, store Store, diskID string) int {
	t.Helper()
	prefix := hostproto.DiskPrefix(diskID) + "frames/"
	out, err := storagetest.Client().ListObjectsV2(t.Context(), &s3.ListObjectsV2Input{Bucket: aws.String(store.Bucket), Prefix: aws.String(prefix)})
	if err != nil {
		t.Fatal(err)
	}
	return len(out.Contents)
}

func storeRemover(store Store) Remover {
	return func(ctx context.Context, _ int64, keys []string, _ int64) error {
		for _, key := range keys {
			if _, err := storagetest.Client().DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &store.Bucket, Key: &key}); err != nil {
				return err
			}
		}
		return nil
	}
}

func requireTools(t *testing.T, tools ...string) {
	t.Helper()
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
}

func run(t *testing.T, name string, args ...string) {
	t.Helper()
	if out, err := exec.CommandContext(t.Context(), name, args...).CombinedOutput(); err != nil {
		t.Fatalf("%s %v: %v: %s", name, args, err, out)
	}
}

type host struct {
	engine *Engine
	bases  imagefsproto.DiskSourcesClient
	stop   func()
}

func newHost(t *testing.T, cacheBytes int64, fetch *http.Client) *host {
	t.Helper()
	dir := testkit.ShortDir(t)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	cfg := snapshotter.Config{
		Root: filepath.Join(dir, "sn"), CacheDir: filepath.Join(dir, "cache"), CacheBytes: cacheBytes, Fetches: 4, VolumeAddr: "127.0.0.1:0",
		HTTP: fetch, Logger: logger, Tracer: noop.NewTracerProvider().Tracer(""),
	}
	socket := filepath.Join(dir, "sn.sock")
	ctx, cancel := context.WithCancel(context.Background())
	ready, served := make(chan struct{}), make(chan error, 1)
	go func() { served <- snapshotter.Serve(ctx, cfg, socket, func() { close(ready) }) }()
	select {
	case <-ready:
	case err := <-served:
		cancel()
		t.Fatal(err)
	}
	client, err := layersource.Dial(socket)
	if err != nil {
		t.Fatal(err)
	}
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		_ = client.Close()
		cancel()
		if err := <-served; err != nil {
			t.Error(err)
		}
		_ = unix.Unmount(filepath.Join(cfg.Root, "disks"), unix.MNT_DETACH)
	}
	t.Cleanup(stop)
	return &host{engine: New(filepath.Join(dir, "d"), client.Disks, logger), bases: client.Disks, stop: stop}
}

func (h *host) grant(t *testing.T, store Store, diskID string) {
	t.Helper()
	creds, err := store.Credentials.Retrieve(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.bases.GrantDisk(t.Context(), &imagefsproto.GrantDiskRequest{DiskId: diskID, Grant: &imagefsproto.BucketGrant{
		Endpoint: store.Endpoint, Region: store.Region, Bucket: store.Bucket, ForcePathStyle: store.ForcePathStyle,
		AccessKeyId: creds.AccessKeyID, SecretAccessKey: creds.SecretAccessKey, ExpiresAt: timestamppb.New(time.Now().Add(time.Hour)),
	}}); err != nil {
		t.Fatal(err)
	}
}

func nbdURI(p diskPaths) string { return "nbd+unix:///" + exportName + "?socket=" + p.nbdSocket() }

func writeExport(t *testing.T, p diskPaths, offset, length int64, pattern byte) {
	t.Helper()
	run(t, "qemu-io", "-f", "raw", "-c", fmt.Sprintf("write -P 0x%02x %d %d", pattern, offset, length), nbdURI(p))
}

func readExport(t *testing.T, p diskPaths) []byte {
	t.Helper()
	out := filepath.Join(t.TempDir(), "disk.raw")
	run(t, toolImage, "convert", "-f", "raw", "-O", "raw", nbdURI(p), out)
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func requireSameDisk(t *testing.T, got, want []byte) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("disk is %d bytes, want %d", len(got), len(want))
	}
	if !bytes.Equal(got, want) {
		for i := range got {
			if got[i] != want[i] {
				t.Fatalf("disk differs first at byte %d: %#x, want %#x", i, got[i], want[i])
			}
		}
	}
}

func attachUnmounted(t *testing.T, h *host, store Store, req AttachRequest) (diskPaths, *diskState) {
	t.Helper()
	h.grant(t, store, req.DiskID)
	p, err := h.engine.paths(req.DiskID)
	if err != nil {
		t.Fatal(err)
	}
	state, err := loadState(p)
	if err != nil {
		t.Fatal(err)
	}
	state, err = h.engine.start(t.Context(), p, state, req, "/unused")
	if err != nil {
		t.Fatal(err)
	}
	pid := state.Attachment.DaemonPID
	t.Cleanup(func() {
		if err := h.engine.served(p, &attachment{DaemonPID: pid}).stop(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return p, state
}

func (h *host) sealUnmounted(t *testing.T, p diskPaths, state *diskState) bool {
	t.Helper()
	client, err := h.engine.served(p, state.Attachment).dialMonitor(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.close() }()
	if err := reconcileHead(t.Context(), p, state, client); err != nil {
		t.Fatal(err)
	}
	layers := len(state.Layers)
	if err := sealFrozen(t.Context(), p, state, client); err != nil {
		t.Fatal(err)
	}
	return len(state.Layers) > layers
}

func publish(t *testing.T, e *Engine, diskID string, store Store, final bool, orphans ...Generation) []Published {
	t.Helper()
	var recorded []Published
	err := e.Publish(t.Context(), diskID, store, final, func(_ context.Context, uploaded Published) ([]Generation, error) {
		recorded = append(recorded, uploaded)
		return orphans, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return recorded
}

func publishOne(t *testing.T, e *Engine, diskID string, store Store, final bool, orphans ...Generation) Published {
	t.Helper()
	recorded := publish(t, e, diskID, store, final, orphans...)
	if len(recorded) != 1 {
		t.Fatalf("published %+v, want one generation", recorded)
	}
	return recorded[0]
}

func uploadUnrecorded(t *testing.T, e *Engine, diskID string, store Store) Published {
	t.Helper()
	var left Published
	unrecorded := errors.New("the control plane did not answer")
	err := e.Publish(t.Context(), diskID, store, false, func(_ context.Context, uploaded Published) ([]Generation, error) {
		left = uploaded
		return nil, unrecorded
	})
	if !errors.Is(err, unrecorded) {
		t.Fatalf("a publish nothing recorded returned %v", err)
	}
	return left
}

func reload(t *testing.T, p diskPaths) *diskState {
	t.Helper()
	state, err := requireState(p)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func baseOf(p Published) *Generation {
	return &Generation{Generation: p.Generation, IndexSHA256: p.IndexSHA256}
}
