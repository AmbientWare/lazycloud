package hostsession_test

import (
	"cmp"
	"strings"
	"testing"
	"time"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/images"
	"github.com/AmbientWare/lazycloud/internal/platformimages"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func TestSessionsSendPlatformImagesOnceConverted(t *testing.T) {
	t.Parallel()
	h := start(t, grantsLasting(refreshedLifetime))
	_, ctx := h.enroll()
	ready, failing := platformimages.Builder, platformimages.Mount
	readyMirror, failingMirror, oldMirror := reference("builder-copy"), reference("mount-copy"), reference("old-mount-copy")
	readyLayer, failingLayer, oldLayer := h.storeLayer("builder"), h.storeLayer("mount"), h.storeLayer("old mount")
	h.publish(readyMirror, readyLayer)
	h.publish(oldMirror, oldLayer)
	if _, err := h.pool.Exec(t.Context(), `insert into platform_images (reference, architecture, mirror, failure, failed_at)
		values ($1, 'amd64', $2, null, null), ($3, 'amd64', null, 'a layer cannot be converted', now()),
		       ('docker.io/library/busybox:1.36@sha256:' || repeat('d', 64), 'amd64', $4, null, null)`, ready, readyMirror, failing, oldMirror); err != nil {
		t.Fatal(err)
	}
	unknown := reference("unknown-copy")

	in := commands(t, openHello(t, ctx, h.client, &hostproto.Hello{
		BootId: "boot-1", PlatformImages: []string{ready, failing}, RunningPlatformImages: []string{oldMirror, readyMirror, unknown},
	}))
	platform := func(match func(*hostproto.PlatformImage) bool) *hostproto.PlatformImage {
		t.Helper()
		var found *hostproto.PlatformImage
		next(t, in, func(m *hostproto.ServerMessage) bool {
			for _, image := range m.GetPlatformImages().GetImages() {
				if image.GetImage() == unknown {
					t.Fatalf("a copy the server does not know was granted: %v", image)
				}
				if found == nil && match(image) {
					found = image
				}
			}
			return found != nil
		})
		return found
	}
	first := next(t, in, func(m *hostproto.ServerMessage) bool { return m.GetPlatformImages() != nil }).GetPlatformImages().GetImages()
	sent := map[string]*hostproto.PlatformImage{}
	for _, image := range first {
		sent[cmp.Or(image.GetImage(), image.GetReference())] = image
	}
	if got := sent[readyMirror]; got.GetReference() != ready || got.GetPlatform() != "linux/amd64" || len(got.GetLayers()) != 1 ||
		got.GetLayers()[0].GetDiffId() != string(readyLayer.diffID) {
		t.Fatalf("the converted image is sent with its copy and grants: %v", got)
	}
	if got := sent[failing]; got.GetFailure() == "" || got.GetImage() != "" {
		t.Fatalf("an image that cannot be converted is sent with its reason: %v", got)
	}
	if got := sent[oldMirror]; len(got.GetLayers()) != 1 || got.GetLayers()[0].GetDiffId() != string(oldLayer.diffID) {
		t.Fatalf("a running copy of a previous release is sent with its grants: %v", got)
	}
	if sent[unknown] != nil {
		t.Fatalf("a copy the server does not know was granted: %v", sent[unknown])
	}

	h.publish(failingMirror, failingLayer)
	if _, err := h.pool.Exec(t.Context(), "update platform_images set mirror = $2, failure = null, failed_at = null where reference = $1",
		failing, failingMirror); err != nil {
		t.Fatal(err)
	}
	if _, err := h.pool.Exec(t.Context(), "select pg_notify($1, $2)", string(database.ChannelImageBuild), images.PlatformConverted); err != nil {
		t.Fatal(err)
	}
	converted := platform(func(image *hostproto.PlatformImage) bool {
		return image.GetReference() == failing && image.GetImage() != ""
	})
	if converted.GetImage() != failingMirror || converted.GetLayers()[0].GetDiffId() != string(failingLayer.diffID) {
		t.Fatalf("the image converted meanwhile is sent: %v", converted)
	}

	refreshed := map[string]bool{}
	platform(func(image *hostproto.PlatformImage) bool {
		if first := sent[image.GetImage()]; first != nil && image.GetLayers()[0].GetExpiresAt().AsTime().After(first.GetLayers()[0].GetExpiresAt().AsTime()) {
			refreshed[image.GetImage()] = true
		}
		return refreshed[readyMirror] && refreshed[oldMirror]
	})
	if n := dbtest.One[int](t, h.pool, "select count(*) from image_reference_uses where reference = any($1)", []string{readyMirror, failingMirror}); n != 2 {
		t.Fatalf("%d of the sent copies are live for the layer sweep", n)
	}
}

func TestAnAgentOfAnotherReleaseGetsItsUpdate(t *testing.T) {
	t.Parallel()
	h := start(t)
	if err := h.compute.PublishAgentRelease(t.Context(), compute.AgentRelease{
		Version: "v2", SHA256: map[string]string{"amd64": strings.Repeat("a", 64)}, RolloutPercent: 100,
	}); err != nil {
		t.Fatal(err)
	}
	_, ctx := h.enroll()
	old := "docker.io/moby/buildkit:v0.30.0-rootless@sha256:" + strings.Repeat("a", 64)
	in := commands(t, openHello(t, ctx, h.client, &hostproto.Hello{
		BootId: "boot-1", AgentVersion: "v1", Updatable: true, PlatformImages: []string{old, platformimages.Mount},
	}))
	var failure string
	updated := false
	deadline := time.After(testkit.WaitLimit)
	for failure == "" || !updated {
		select {
		case m, ok := <-in:
			if !ok {
				t.Fatal("the session ended")
			}
			for _, image := range m.GetPlatformImages().GetImages() {
				if image.GetReference() == old {
					failure = image.GetFailure()
				}
			}
			updated = updated || m.GetUpdate().GetVersion() == "v2"
		case <-deadline:
			t.Fatalf("failure %q, update %v", failure, updated)
		}
	}
	if n := dbtest.One[int](t, h.pool, "select count(*) from platform_images where reference = $1", old); n != 0 {
		t.Fatal("the server converts an image it does not know")
	}
}
