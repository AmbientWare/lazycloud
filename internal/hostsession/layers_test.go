package hostsession_test

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/hostsession"
	"github.com/AmbientWare/lazycloud/internal/imagefs"
	"github.com/AmbientWare/lazycloud/internal/imagefs/imagefsproto"
	"github.com/AmbientWare/lazycloud/internal/storage"
	"github.com/AmbientWare/lazycloud/internal/storage/storagetest"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

type storedLayer struct {
	id     uuid.UUID
	diffID imagefs.Digest
	index  []byte
}

func (h *harness) storeLayer(contents string) storedLayer {
	h.t.Helper()
	var layer bytes.Buffer
	tw := tar.NewWriter(&layer)
	if err := tw.WriteHeader(&tar.Header{Name: "file", Mode: 0o644, Size: int64(len(contents)), Typeflag: tar.TypeReg}); err != nil {
		h.t.Fatal(err)
	}
	if _, err := io.WriteString(tw, contents); err != nil {
		h.t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		h.t.Fatal(err)
	}
	var data bytes.Buffer
	ix, err := imagefs.Convert(h.t.Context(), &layer, &data)
	if err != nil {
		h.t.Fatal(err)
	}
	index, err := ix.Marshal()
	if err != nil {
		h.t.Fatal(err)
	}
	l := storedLayer{id: uuid.New(), diffID: ix.Layer, index: index}
	upload, err := h.store.CreateLayerUpload(h.t.Context(), l.id, int64(data.Len()))
	if err != nil {
		h.t.Fatal(err)
	}
	urls, err := h.store.PresignLayerUpload(h.t.Context(), l.id, upload, int64(data.Len()), int64(len(index)), time.Minute)
	if err != nil {
		h.t.Fatal(err)
	}
	put := func(target string, body []byte) string {
		req, err := http.NewRequestWithContext(h.t.Context(), http.MethodPut, target, bytes.NewReader(body))
		if err != nil {
			h.t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			h.t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			h.t.Fatalf("upload: %s", resp.Status)
		}
		return resp.Header.Get("ETag")
	}
	put(urls.Index, index)
	etags := make([]string, len(urls.DataParts))
	for n, part := range urls.DataParts {
		body := data.Bytes()[int64(n)*storage.LayerPartBytes : min(int64(n+1)*storage.LayerPartBytes, int64(data.Len()))]
		etags[n] = put(part, body)
	}
	if err := h.store.CompleteLayerUpload(h.t.Context(), l.id, upload, etags); err != nil {
		h.t.Fatal(err)
	}
	if _, err := h.pool.Exec(h.t.Context(), `insert into image_layers (id, blob_digest, diff_id, frames)
		values ($1, $2, $3, $4)`, l.id, randomDigest(), ix.Layer, len(ix.Frames)); err != nil {
		h.t.Fatal(err)
	}
	return l
}

func randomDigest() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return "sha256:" + hex.EncodeToString(b)
}

func (h *harness) publish(reference string, layers ...storedLayer) {
	h.t.Helper()
	for n, l := range layers {
		if _, err := h.pool.Exec(h.t.Context(), `insert into image_reference_layers (reference, position, layer_id) values ($1, $2, $3)`,
			reference, n, l.id); err != nil {
			h.t.Fatal(err)
		}
	}
}

func (h *harness) startingImage(host compute.HostID, reference string) uuid.UUID {
	h.t.Helper()
	sum := sha256.Sum256([]byte(reference))
	id := "img_" + hex.EncodeToString(sum[:12])
	if _, err := h.pool.Exec(h.t.Context(), `insert into images (digest, id, dockerfile, python_version, architecture, reference, ready_at)
		values ($1, $2, 'FROM scratch', '3.12', 'amd64', $3, now()) on conflict do nothing`, sum[:], id, reference); err != nil {
		h.t.Fatal(err)
	}
	_, container := h.startingWith(host, `{"handler": "reports:summarize", "image": {"python_version": "3.12", "image_id": "`+id+`", "reference": "`+reference+`"}}`)
	return container
}

func reference(name string) string {
	sum := sha256.Sum256([]byte(name + uuid.NewString()))
	return "registry.test/lazycloud/images/" + name + "@sha256:" + hex.EncodeToString(sum[:])
}

func commands(t *testing.T, stream hostStream) <-chan *hostproto.ServerMessage {
	t.Helper()
	out := make(chan *hostproto.ServerMessage, 64)
	go func() {
		defer close(out)
		for {
			msg, err := stream.Recv()
			if err != nil {
				return
			}
			out <- msg
		}
	}()
	return out
}

func next(t *testing.T, in <-chan *hostproto.ServerMessage, timeout time.Duration, match func(*hostproto.ServerMessage) bool) *hostproto.ServerMessage {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case msg, ok := <-in:
			if !ok {
				t.Fatal("session ended")
			}
			if match(msg) {
				return msg
			}
		case <-deadline:
			t.Fatal("no matching command in time")
			return nil
		}
	}
}

func diffIDs(grants []*imagefsproto.LayerGrant) []string {
	out := make([]string, len(grants))
	for n, g := range grants {
		out[n] = g.GetDiffId()
	}
	return out
}

func TestStartCarriesOnlyItsImageLayers(t *testing.T) {
	t.Parallel()
	h := start(t)
	host, ctx := h.enroll()
	other, _ := h.enroll()
	base, appA, appB := h.storeLayer("base"), h.storeLayer("app a"), h.storeLayer("app b")
	refA, refB := reference("a"), reference("b")
	h.publish(refA, base, appA)
	h.publish(refB, base, appB)

	mine := h.startingImage(host, refA)
	replica := h.startingImage(host, refA)
	h.startingImage(other, refB)
	old := reference("old")
	unconverted := h.startingImage(host, old)
	_, managed := h.startingWith(host, `{"handler": "reports:summarize", "image": {"python_version": "3.12"}}`)

	in := commands(t, open(t, ctx, h.client))
	starts := map[string]*hostproto.StartContainer{}
	for len(starts) < 3 {
		msg := next(t, in, 5*time.Second, func(m *hostproto.ServerMessage) bool { return m.GetStart() != nil || m.GetLayerGrants() != nil })
		if msg.GetLayerGrants() != nil {
			t.Fatalf("the host got grants outside a start: %v", diffIDs(msg.GetLayerGrants().GetLayers()))
		}
		starts[msg.GetStart().GetContainerId()] = msg.GetStart()
	}
	got := starts[mine.String()]
	if r := starts[replica.String()]; r == nil || len(r.GetLayers()) != 2 ||
		!r.GetLayers()[0].GetExpiresAt().AsTime().Equal(got.GetLayers()[0].GetExpiresAt().AsTime()) {
		t.Fatalf("replica start %v", r.GetLayers())
	}
	if want := []string{string(base.diffID), string(appA.diffID)}; got == nil || !slices.Equal(diffIDs(got.GetLayers()), want) {
		t.Fatalf("start of image a carries %v, want %v", diffIDs(got.GetLayers()), want)
	}
	if !strings.Contains(got.GetLayers()[1].GetIndexUrl(), appA.id.String()) || strings.Contains(got.GetLayers()[1].GetIndexUrl(), appB.id.String()) {
		t.Fatalf("app layer URL %s", got.GetLayers()[1].GetIndexUrl())
	}
	if m := starts[managed.String()]; m == nil || m.GetImage() != managedReference("3.12") || len(m.GetLayers()) != 1 {
		t.Fatalf("managed image start %v", m)
	}
	if _, sent := starts[unconverted.String()]; sent {
		t.Fatal("an image without converted layers was started")
	}
	var state string
	var conversions int
	if err := h.pool.QueryRow(t.Context(), `select state, (select count(*) from image_builds b join images i on i.digest = b.image_digest
		where i.dockerfile = 'FROM ' || $2 || E'\n' and b.state = 'building') from containers where id = $1`, unconverted, old).
		Scan(&state, &conversions); err != nil {
		t.Fatal(err)
	}
	if state != "starting" || conversions != 1 {
		t.Fatalf("a container waiting for its image's layers is %s with %d conversion builds", state, conversions)
	}
}

func TestGrantDueInTheSyncOfItsStartIsSignedAgain(t *testing.T) {
	t.Parallel()
	h := start(t, grantsLasting(time.Nanosecond))
	host, ctx := h.enroll()
	ref := reference("a")
	h.publish(ref, h.storeLayer("granted"))
	h.startingImage(host, ref)

	in := commands(t, open(t, ctx, h.client))
	first := next(t, in, testkit.WaitLimit, func(m *hostproto.ServerMessage) bool { return m.GetStart() != nil }).GetStart().GetLayers()[0]
	refresh := next(t, in, testkit.WaitLimit, func(m *hostproto.ServerMessage) bool { return m.GetLayerGrants() != nil }).GetLayerGrants().GetLayers()[0]
	if !refresh.GetExpiresAt().AsTime().After(first.GetExpiresAt().AsTime()) {
		t.Fatalf("refresh expires %s, start %s", refresh.GetExpiresAt().AsTime(), first.GetExpiresAt().AsTime())
	}
}

func TestLayerGrantsOpenOnlyTheirObjectAndRefreshWhileUsed(t *testing.T) {
	t.Parallel()
	const lifetime = 2 * time.Second
	h := start(t, grantsLasting(lifetime))
	host, ctx := h.enroll()
	layer, other := h.storeLayer("granted"), h.storeLayer("not granted")
	ref := reference("a")
	h.publish(ref, layer)
	h.publish(reference("b"), other)
	container := h.startingImage(host, ref)

	in := commands(t, open(t, ctx, h.client))
	first := next(t, in, 5*time.Second, func(m *hostproto.ServerMessage) bool { return m.GetStart() != nil }).GetStart().GetLayers()[0]

	status, body, _ := testkit.Get(t, first.GetIndexUrl(), nil)
	if status != http.StatusOK || !bytes.Equal(body, layer.index) {
		t.Fatalf("granted index: %d", status)
	}
	if status, _, _ := testkit.Get(t, first.GetDataUrl(), http.Header{"Range": {"bytes=0-3"}}); status != http.StatusPartialContent {
		t.Fatalf("range read of granted data: %d", status)
	}
	swapped := map[string]string{
		"another layer's index": strings.Replace(first.GetIndexUrl(), layer.id.String(), other.id.String(), 1),
		"another layer's data":  strings.Replace(first.GetDataUrl(), layer.id.String(), other.id.String(), 1),
		"the pair's data":       strings.Replace(first.GetIndexUrl(), "/index?", "/data?", 1),
	}
	for name, target := range swapped {
		if target == first.GetIndexUrl() || target == first.GetDataUrl() {
			t.Fatalf("%s: the URL did not change", name)
		}
		if status, _, _ := testkit.Get(t, target, nil); status != http.StatusForbidden {
			t.Fatalf("%s with a granted signature: %d", name, status)
		}
	}
	if u, _ := url.Parse(first.GetIndexUrl()); u.Query().Get("X-Amz-Signature") == "" {
		t.Fatalf("index URL is not presigned: %s", first.GetIndexUrl())
	}

	refresh := next(t, in, lifetime, func(m *hostproto.ServerMessage) bool { return m.GetLayerGrants() != nil }).GetLayerGrants().GetLayers()
	if !slices.Equal(diffIDs(refresh), []string{string(layer.diffID)}) {
		t.Fatalf("refresh names %v", diffIDs(refresh))
	}
	if !refresh[0].GetExpiresAt().AsTime().After(first.GetExpiresAt().AsTime()) || !time.Now().Before(first.GetExpiresAt().AsTime()) {
		t.Fatalf("refresh expires %s, first %s", refresh[0].GetExpiresAt().AsTime(), first.GetExpiresAt().AsTime())
	}
	testkit.Eventually(t, "the expired URL is refused", func() bool {
		status, _, _ := testkit.Get(t, first.GetIndexUrl(), nil)
		return status != http.StatusOK
	})
	latest := next(t, in, lifetime, func(m *hostproto.ServerMessage) bool {
		layers := m.GetLayerGrants().GetLayers()
		return len(layers) > 0 && time.Until(layers[0].GetExpiresAt().AsTime()) > time.Second
	}).GetLayerGrants().GetLayers()[0]
	if status, body, _ := testkit.Get(t, latest.GetIndexUrl(), nil); status != http.StatusOK || !bytes.Equal(body, layer.index) {
		t.Fatalf("refreshed index after the first expired: %d", status)
	}

	if _, err := h.pool.Exec(t.Context(), `update containers set state = 'stopped', stop_reason = 'stopped', stopped_at = now() where id = $1`, container); err != nil {
		t.Fatal(err)
	}
	next(t, in, 5*time.Second, func(m *hostproto.ServerMessage) bool { return m.GetStop().GetContainerId() == container.String() })
	quiet := time.After(lifetime / 2)
	for {
		select {
		case msg := <-in:
			if msg.GetLayerGrants() != nil {
				t.Fatal("grants continued after the image's last container stopped")
			}
		case <-quiet:
			return
		}
	}
}

func TestReconnectedSessionGrantsRunningImages(t *testing.T) {
	t.Parallel()
	h := start(t)
	host, ctx := h.enroll()
	_, managed := h.startingWith(host, `{"handler": "reports:summarize", "image": {"python_version": "3.12"}}`)
	layer := h.storeLayer("stopped image")
	ref := reference("stopped")
	h.publish(ref, layer)
	stopped := h.startingImage(host, ref)

	first, closeFirst := context.WithCancel(ctx)
	in := commands(t, open(t, first, h.client))
	for range 2 {
		next(t, in, 5*time.Second, func(m *hostproto.ServerMessage) bool { return m.GetStart() != nil })
	}
	closeFirst()
	if _, err := h.pool.Exec(t.Context(), `update containers set state = 'ready', ready_at = now() where id = $1`, managed); err != nil {
		t.Fatal(err)
	}
	if _, err := h.pool.Exec(t.Context(), `update containers set state = 'stopped', stop_reason = 'stopped', stopped_at = now() where id = $1`, stopped); err != nil {
		t.Fatal(err)
	}

	in = commands(t, open(t, ctx, h.client, &hostproto.ContainerReport{
		ContainerId: managed.String(), Phase: hostproto.ContainerPhase_CONTAINER_PHASE_READY, ObservedAt: timestamppb.Now(),
	}))
	grants := next(t, in, 5*time.Second, func(m *hostproto.ServerMessage) bool { return m.GetLayerGrants() != nil }).GetLayerGrants().GetLayers()
	if len(grants) != 1 || grants[0].GetDiffId() == string(layer.diffID) {
		t.Fatalf("the reopened session granted %v", diffIDs(grants))
	}
	for _, msg := range h.synced(host, in) {
		if msg.GetLayerGrants() != nil {
			t.Fatalf("the reopened session also granted %v", diffIDs(msg.GetLayerGrants().GetLayers()))
		}
	}
}

func bucketOf(t *testing.T, raw string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return strings.SplitN(strings.TrimPrefix(u.Path, "/"), "/", 2)[0]
}

// Garage signs one region, so the platform bucket stands in for that
// region's copy.
func TestALateCopyIsGrantedOnceTheRecheckFindsIt(t *testing.T) {
	t.Parallel()
	cfg := storagetest.Config(t)
	cfg.LayerReplicas = map[string]string{cfg.Region: cfg.Bucket}
	const recheck = 500 * time.Millisecond
	h := serveWith(t, dbtest.New(t), cfg, func(c *hostsession.Config) { c.ReplicaRecheck = recheck })
	host, ctx := h.enroll()
	dbtest.Exec(t, h.pool, "update hosts set region = $1 where id = $2", cfg.Region, uuid.UUID(host))
	layer := h.storeLayer("regional")
	ref := reference("regional")
	h.publish(ref, layer)
	h.startingImage(host, ref)

	in := commands(t, open(t, ctx, h.client))
	first := next(t, in, 5*time.Second, func(m *hostproto.ServerMessage) bool { return m.GetStart() != nil }).GetStart().GetLayers()[0]
	if bucketOf(t, first.GetIndexUrl()) != cfg.LayerBucket || bucketOf(t, first.GetDataUrl()) != cfg.LayerBucket {
		t.Fatalf("an unconfirmed copy was granted: %s", first.GetIndexUrl())
	}
	testkit.Eventually(t, "the copy awaits confirmation", func() bool {
		return dbtest.One[int](t, h.pool, "select count(*) from image_layer_replicas where confirmed_at is null") > 0
	})
	quiet := time.After(2 * recheck)
	for waiting := true; waiting; {
		select {
		case m := <-in:
			if m.GetLayerGrants() != nil {
				t.Fatal("the start's grant was signed again before any copy was confirmed")
			}
		case <-quiet:
			waiting = false
		}
	}
	client := s3.New(s3.Options{
		Region: cfg.Region, BaseEndpoint: aws.String(cfg.Endpoint), UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider(cfg.AccessKeyID, cfg.SecretAccessKey, ""),
	})
	for _, object := range []string{"index", "data"} {
		key := "layers/" + layer.id.String() + "/" + object
		if _, err := client.CopyObject(t.Context(), &s3.CopyObjectInput{
			Bucket: aws.String(cfg.Bucket), Key: aws.String(key), CopySource: aws.String(cfg.LayerBucket + "/" + key),
		}); err != nil {
			t.Fatal(err)
		}
	}
	copied := next(t, in, 10*recheck, func(m *hostproto.ServerMessage) bool {
		layers := m.GetLayerGrants().GetLayers()
		return len(layers) > 0 && bucketOf(t, layers[0].GetIndexUrl()) == cfg.Bucket
	}).GetLayerGrants().GetLayers()[0]
	if bucketOf(t, copied.GetDataUrl()) != cfg.Bucket {
		t.Fatalf("the copy's grant reads data from %s", copied.GetDataUrl())
	}
	if status, body, _ := testkit.Get(t, copied.GetIndexUrl(), nil); status != http.StatusOK || !bytes.Equal(body, layer.index) {
		t.Fatalf("the copy's index: %d", status)
	}
}

func TestAFailedLayerGrantIsIssuedAtALaterSync(t *testing.T) {
	t.Parallel()
	h := start(t)
	host, ctx := h.enroll()
	ref := reference("late")
	container := h.startingImage(host, ref)
	dbtest.Exec(t, h.pool, "update containers set state = 'ready', ready_at = now(), image_reference = $2 where id = $1", container, ref)
	in := commands(t, open(t, ctx, h.client, &hostproto.ContainerReport{
		ContainerId: container.String(), Phase: hostproto.ContainerPhase_CONTAINER_PHASE_READY, ObservedAt: timestamppb.Now(),
	}))
	select {
	case m := <-in:
		if m.GetLayerGrants() != nil {
			t.Fatal("grants were sent for an image with no layers")
		}
	case <-time.After(300 * time.Millisecond):
	}
	layer := h.storeLayer("late")
	h.publish(ref, layer)
	grants := next(t, in, 5*time.Second, func(m *hostproto.ServerMessage) bool { return m.GetLayerGrants() != nil }).GetLayerGrants().GetLayers()
	if !slices.Equal(diffIDs(grants), []string{string(layer.diffID)}) {
		t.Fatalf("the later grant names %v", diffIDs(grants))
	}
}
