package snapshotter

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/AmbientWare/lazycloud/internal/imagefs"
	"github.com/AmbientWare/lazycloud/internal/imagefs/imagefsproto"
)

func digestOf(c byte) imagefs.Digest {
	return imagefs.Digest("sha256:" + strings.Repeat(string(c), 64))
}

func TestSharedLayersLeaveNoCompleteTrace(t *testing.T) {
	t.Parallel()
	cache := newTestCache(t, http.DefaultTransport, 256<<20)
	sources := layerSources{cache: cache}
	base, appA, appB := string(digestOf('a')), string(digestOf('b')), string(digestOf('c'))
	grant := func(name string, layers ...string) {
		t.Helper()
		request := &imagefsproto.GrantRequest{Name: name}
		for _, l := range layers {
			request.Layers = append(request.Layers, &imagefsproto.LayerGrant{DiffId: l, IndexUrl: "http://store/i", DataUrl: "http://store/d",
				ExpiresAt: timestamppb.New(time.Now().Add(time.Hour))})
		}
		if _, err := sources.Grant(t.Context(), request); err != nil {
			t.Fatal(err)
		}
	}
	trace := func(name string, layers ...string) {
		t.Helper()
		if _, err := sources.StartTrace(t.Context(), &imagefsproto.StartTraceRequest{Name: name, Layers: layers}); err != nil {
			t.Fatal(err)
		}
	}
	complete := func(name string) bool {
		t.Helper()
		ended, err := sources.EndTrace(t.Context(), &imagefsproto.EndTraceRequest{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		return ended.GetComplete()
	}
	others := map[string]func(){
		"another start's grant": func() { grant("c2", base, appB) },
		"another start's prefetch": func() {
			if _, err := sources.Prefetch(t.Context(), &imagefsproto.PrefetchRequest{Name: "c2", Layers: []string{base, appB}}); err != nil {
				t.Fatal(err)
			}
		},
	}
	for what, use := range others {
		trace("c1", base, appA)
		use()
		if complete("c1") {
			t.Fatalf("a trace stayed complete through %s of a shared layer", what)
		}
	}
	trace("c1", base, appA)
	trace("c2", base, appB)
	if complete("c1") || complete("c2") {
		t.Fatal("two traces sharing a layer stayed complete")
	}
	trace("c1", base, appA)
	grant("c1", base, appA)
	grant("c2", appB)
	grant("", base, appA)
	if !complete("c1") {
		t.Fatal("a trace's own grant, a refresh, or another start's grant of other layers left it incomplete")
	}
	mounted := cache.mount(newTestStore(t).file(t, "a", random(imagefs.FrameSize)).grantTo(cache).index)
	trace("c1", string(mounted.digest), appA)
	if complete("c1") {
		t.Fatal("a trace started over a mounted layer is complete")
	}
}

type holdingTransport struct {
	release chan struct{}
	waiting atomic.Int64
}

func (h *holdingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(r)
	if err != nil {
		return resp, err
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return nil, err
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	h.waiting.Add(1)
	select {
	case <-h.release:
		return resp, nil
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}
}
