package images_test

import (
	"testing"
	"time"

	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/imagefs/imagefsproto"
	"github.com/AmbientWare/lazycloud/internal/images"
)

func TestStartReadsDoNotGrowWithTheImage(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	ws := f.workspace(t, "a")
	host := f.host(t)
	r, err := f.images.Resolve(ctx, ws, numpy())
	if err != nil {
		t.Fatal(err)
	}
	repository := f.imageRepository(t, r.Image.ID)
	small, large := repository+"@sha256:"+hex64("8"), repository+"@sha256:"+hex64("9")
	convertReference(t, f.pool, f.storage, small, [][]byte{[]byte("small")})
	convertReference(t, f.pool, f.storage, large, [][]byte{[]byte("a"), []byte("b"), []byte("c"), []byte("d")})
	references := []string{small, large}
	for _, seed := range []string{"a", "b"} {
		reference := "registry.test/lazycloud/images/" + seed + "@sha256:" + hex64(seed)
		convertReference(t, f.pool, f.storage, reference, [][]byte{[]byte(seed)})
		references = append(references, reference)
	}

	counter := &dbtest.StatementCounter{}
	traced := dbtest.Traced(t, f.pool, counter)
	im := newImages(t, traced, f.execution, f.secrets, f.storage, images.Config{
		PlatformTransferBackoff: images.PlatformTransferBackoff,
		Registry:                f.registry, Repository: "lazycloud", Insecure: true, ManagedBase: f.registry + "/library/python:{version}-slim",
	})
	statements := func(call func() error) int64 {
		t.Helper()
		before := counter.N.Load()
		if err := call(); err != nil {
			t.Fatal(err)
		}
		return counter.N.Load() - before
	}
	reads := func(n int) []*imagefsproto.FrameRead {
		out := make([]*imagefsproto.FrameRead, n)
		for layer := range out {
			out[layer] = &imagefsproto.FrameRead{Layer: uint32(layer)}
		}
		return out
	}
	costs := []struct {
		name      string
		one, four func() error
	}{
		{
			"pinned pull",
			func() error { _, err := im.ConvertedPull(ctx, ws, r.Image.ID, small); return err },
			func() error { _, err := im.ConvertedPull(ctx, ws, r.Image.ID, large); return err },
		},
		{
			"grants",
			func() error { _, err := im.LayerReadURLs(ctx, references[:1], host, time.Minute); return err },
			func() error { _, err := im.LayerReadURLs(ctx, references, host, time.Minute); return err },
		},
		{
			"trace record",
			func() error { return im.RecordTrace(ctx, ws, small, reads(1)) },
			func() error { return im.RecordTrace(ctx, ws, large, reads(4)) },
		},
	}
	statements(costs[0].one)
	for _, c := range costs {
		one, four := statements(c.one), statements(c.four)
		t.Logf("%s: %d statements, then %d", c.name, one, four)
		if one != four {
			t.Errorf("%s took %d statements for one and %d for four", c.name, one, four)
		}
	}
}
