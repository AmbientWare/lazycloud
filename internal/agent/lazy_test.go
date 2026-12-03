//go:build hostruntime

package agent

import (
	"testing"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/containerd/platforms"
	"github.com/distribution/reference"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs/layersource"
)

func dialContainerd(t *testing.T) *containerd.Client {
	t.Helper()
	ctrd, err := containerd.New(layersource.ContainerdSocket, containerd.WithDefaultNamespace(layersource.DockerNamespace))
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

	start := withImage(t, e.podCommand(command), image)
	id := start.GetStart().GetContainerId()
	start.GetStart().RecordTrace = true
	s.send(t, start)
	var reported *hostproto.StartupTrace
	dropped := ""
	s.await(t, "the startup trace of "+id, func() bool {
		reported, dropped = s.traces[id], e.logged("startup trace dropped", id)
		return reported != nil || dropped != ""
	})
	if reported == nil {
		t.Fatal(dropped)
	}
	if len(reported.GetTrace().GetReads()) == 0 {
		t.Fatalf("the host reported %v", reported)
	}
	s.phase(t, id, exited)

	next := withImage(t, e.podCommand(command), image)
	next.GetStart().Prefetch = reported.GetTrace()
	s.send(t, next)
	if exit := s.phase(t, next.GetStart().GetContainerId(), exited).GetExit(); exit.GetReason() != hostproto.ExitReason_EXIT_REASON_EXITED || exit.GetExitCode() != 0 {
		t.Fatalf("a start prefetching the trace exited %v", exit)
	}
}
