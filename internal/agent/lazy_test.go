//go:build hostruntime

package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/containerd/platforms"
	"github.com/distribution/reference"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs/imagefsproto"
	"github.com/AmbientWare/lazycloud/internal/platformimages"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

var lazyImages = []string{testImage, alpineImage, testDockerImage, platformimages.Builder, platformimages.Mount}

var imageLayers = map[string][]*imagefsproto.LayerGrant{}

var layerBucket string

func convertLazyImages(ctx context.Context, endpoint, region, bucket, accessKeyID, secretAccessKey string) error {
	convert := exec.CommandContext(ctx, "go", "run", "../imagefs/imagefstest/convert",
		"-endpoint", endpoint, "-region", region, "-bucket", bucket, "-prefix", "agent-test/layers/", "-expires", "12h")
	convert.Args = append(convert.Args, lazyImages...)
	convert.Env = append(os.Environ(), "AWS_ACCESS_KEY_ID="+accessKeyID, "AWS_SECRET_ACCESS_KEY="+secretAccessKey)
	convert.Stderr = os.Stderr
	out, err := convert.Output()
	if err != nil {
		return fmt.Errorf("convert the test images: %w", err)
	}
	var grants map[string][]json.RawMessage
	if err := json.Unmarshal(out, &grants); err != nil {
		return fmt.Errorf("read the test images' grants: %w", err)
	}
	for _, ref := range lazyImages {
		for _, encoded := range grants[ref] {
			grant := &imagefsproto.LayerGrant{}
			if err := protojson.Unmarshal(encoded, grant); err != nil {
				return fmt.Errorf("read a grant of %s: %w", ref, err)
			}
			imageLayers[ref] = append(imageLayers[ref], grant)
		}
		if len(imageLayers[ref]) == 0 {
			return fmt.Errorf("%s converted to no layers", ref)
		}
	}
	return nil
}

func withImage(start *hostproto.ServerMessage, image string) *hostproto.ServerMessage {
	start.GetStart().Image = copies[image]
	start.GetStart().Layers = imageLayers[image]
	return start
}

func dialContainerd(t *testing.T) *containerd.Client {
	t.Helper()
	ctrd, err := containerd.New(ContainerdSocket, containerd.WithDefaultNamespace("moby"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ctrd.Close() })
	return ctrd
}

// storedBlobs lists the blobs in containerd's content store, which may hold
// a layer an earlier pull stored.
func storedBlobs(t *testing.T) map[string]bool {
	t.Helper()
	stored := map[string]bool{}
	err := dialContainerd(t).ContentStore().Walk(t.Context(), func(info content.Info) error {
		stored[info.Digest.String()] = true
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return stored
}

// noLayerAdded fails if the content store holds a layer blob of image that
// was not there before: a lazy pull downloads manifests and configs only.
func noLayerAdded(t *testing.T, image string, before map[string]bool) {
	t.Helper()
	ctx := t.Context()
	ctrd := dialContainerd(t)
	named, err := reference.ParseDockerRef(image)
	if err != nil {
		t.Fatal(err)
	}
	img, err := ctrd.GetImage(ctx, named.String())
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := images.Manifest(ctx, ctrd.ContentStore(), img.Target(), platforms.Default())
	if err != nil {
		t.Fatal(err)
	}
	for _, layer := range manifest.Layers {
		_, err := ctrd.ContentStore().Info(ctx, layer.Digest)
		if err == nil && !before[layer.Digest.String()] {
			t.Fatalf("the pull of %s downloaded layer blob %s", image, layer.Digest)
		}
		if err != nil && !cerrdefs.IsNotFound(err) {
			t.Fatal(err)
		}
	}
}

func TestARecordedStartupTraceIsReportedAndPrefetched(t *testing.T) {
	t.Parallel()
	const image = alpineImage
	e := newEnv(t)
	e.startAgent()
	s := e.session()
	command := &hostproto.PodWorkload{Command: []string{"python3", "-c", "import email, http.client, json, sqlite3"}}

	start := withImage(e.podCommand(command), image)
	id := start.GetStart().GetContainerId()
	start.GetStart().RecordTrace = true
	s.send(t, start)
	var reported *hostproto.StartupTrace
	ended := false
	for deadline := time.After(testkit.WaitLimit); reported == nil; {
		select {
		case m, ok := <-s.msgs:
			if !ok {
				t.Fatal("session closed")
			}
			reported = m.GetStartupTrace()
			if r := m.GetContainer(); r.GetContainerId() == id && r.GetPhase() == exited {
				ended = true
			}
		case <-time.After(50 * time.Millisecond):
			if dropped := e.logged("startup trace dropped", id); dropped != "" {
				t.Fatal(dropped)
			}
		case <-deadline:
			t.Fatal("timed out waiting for the startup trace")
		}
	}
	if reported.GetContainerId() != id || len(reported.GetTrace().GetReads()) == 0 {
		t.Fatalf("the host reported %v", reported)
	}
	if !ended {
		s.phase(t, id, exited)
	}

	next := withImage(e.podCommand(command), image)
	next.GetStart().Prefetch = reported.GetTrace()
	s.send(t, next)
	if exit := s.phase(t, next.GetStart().GetContainerId(), exited).GetExit(); exit.GetReason() != hostproto.ExitReason_EXIT_REASON_EXITED || exit.GetExitCode() != 0 {
		t.Fatalf("a start prefetching the trace exited %v", exit)
	}
}
