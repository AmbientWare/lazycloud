package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

const (
	maxConversions     = 4
	maxPublishRounds   = 4
	publishCallTimeout = time.Minute
	transferAttempts   = 5
	transferBackoff    = 500 * time.Millisecond
)

var errLayerContent = errors.New("the layer cannot be converted")

func retryTransfer(ctx context.Context, fn func() error) error {
	content := func(err error) bool { return errors.Is(err, errLayerContent) }
	return imagefs.Retry(ctx, transferAttempts, transferBackoff, content, fn) //nolint:wrapcheck // fn's error.
}

type layerPublish struct {
	c                     *container
	build                 *hostproto.ImageBuild
	dir                   string
	blobs                 string
	logs                  buildLogs
	options               []name.Option
	auth                  authn.Authenticator
	converting, uploading chan struct{}
	running               sync.WaitGroup
	results               chan layerResult
	layers                map[string]*publishedLayer

	preparing sync.WaitGroup
	aheadCtx  context.Context //nolint:containedctx // Bounds the conversions ahead starts.
	stopAhead context.CancelFunc

	mu       sync.Mutex
	prepared map[string]*preparedLayer
}

type preparedLayer struct {
	done      chan struct{}
	converted *imagefs.ConvertedFile
	err       error
}

type publishedLayer struct {
	converted *imagefs.ConvertedFile
	rounds    int
	busy      bool
	sized     *hostproto.ConvertedLayer
	uploaded  *hostproto.UploadedLayer
}

type layerResult struct {
	layer *publishedLayer
	done  func()
	err   error
}

func newLayerPublish(ctx context.Context, c *container, build *hostproto.ImageBuild, dir, blobs string, logs buildLogs) *layerPublish {
	p := &layerPublish{
		c: c, build: build, dir: dir, blobs: blobs, logs: logs, auth: authn.Anonymous,
		converting: make(chan struct{}, maxConversions), uploading: make(chan struct{}, maxConversions),
		results: make(chan layerResult), layers: map[string]*publishedLayer{}, prepared: map[string]*preparedLayer{},
	}
	p.aheadCtx, p.stopAhead = context.WithCancel(ctx)
	if build.GetInsecureRegistry() {
		p.options = append(p.options, name.Insecure)
	}
	registry, _, _ := strings.Cut(build.GetPushRepository(), "/")
	if login := build.GetRegistryAuth()[registry]; login != nil {
		p.auth = authn.FromConfig(authn.AuthConfig{Username: login.GetUsername(), Password: login.GetPassword(), IdentityToken: login.GetIdentityToken()})
	}
	return p
}

func (p *layerPublish) publish(ctx context.Context, request *hostproto.CompleteImageBuildRequest) error {
	ctx, cancel := context.WithCancel(ctx)
	defer p.stopAhead()
	defer p.running.Wait()
	defer cancel()
	began := time.Now()
	for {
		resp := p.c.completeBuild(ctx, request)
		uploads := resp.GetLayerUploads()
		if len(uploads) == 0 {
			if resp != nil && len(p.layers) > 0 {
				p.logs.add(ctx, fmt.Sprintf("converted and stored %d layers in %s", len(p.layers), time.Since(began).Round(time.Millisecond)))
			}
			return nil
		}
		if err := p.start(ctx, uploads); err != nil {
			return err
		}
		var err error
		if request.ConvertedLayers, request.UploadedLayers, err = p.next(ctx); err != nil {
			return err
		}
	}
}

func (p *layerPublish) start(ctx context.Context, uploads []*hostproto.LayerUpload) error {
	conversions := 0
	for _, u := range uploads {
		l := p.layers[u.GetBlobDigest()]
		if l == nil {
			l = &publishedLayer{}
			p.layers[u.GetBlobDigest()] = l
		}
		if l.busy || l.sized != nil || l.uploaded != nil {
			continue
		}
		if l.rounds++; l.rounds > maxPublishRounds {
			return fmt.Errorf("layer %s was still not stored after %d rounds", u.GetBlobDigest(), maxPublishRounds)
		}
		switch converted := l.converted; {
		case converted == nil:
			conversions++
			p.run(ctx, l, func() (func(), error) {
				converted, err := p.converted(ctx, u.GetBlobDigest(), u.GetDiffId())
				return func() { l.converted, l.sized = converted, sizes(u, converted) }, err
			})
		case u.GetIndexUrl() != "":
			p.run(ctx, l, func() (func(), error) {
				uploaded, err := p.upload(ctx, converted, u)
				return func() { l.uploaded = uploaded }, err
			})
		default:
			l.sized = sizes(u, converted)
		}
	}
	if conversions > 0 {
		p.logs.add(ctx, fmt.Sprintf("converting %d layers", conversions))
	}
	return nil
}

func sizes(u *hostproto.LayerUpload, l *imagefs.ConvertedFile) *hostproto.ConvertedLayer {
	return &hostproto.ConvertedLayer{BlobDigest: u.GetBlobDigest(), DataBytes: l.DataBytes, IndexBytes: int64(len(l.Index))}
}

func (p *layerPublish) run(ctx context.Context, l *publishedLayer, work func() (func(), error)) {
	l.busy = true
	p.running.Go(func() {
		done, err := work()
		select {
		case p.results <- layerResult{layer: l, done: done, err: err}:
		case <-ctx.Done():
		}
	})
}

func (p *layerPublish) next(ctx context.Context) ([]*hostproto.ConvertedLayer, []*hostproto.UploadedLayer, error) {
	for {
		var sized []*hostproto.ConvertedLayer
		var uploaded []*hostproto.UploadedLayer
		busy := false
		for _, l := range p.layers {
			if l.sized != nil {
				sized = append(sized, l.sized)
			}
			if l.uploaded != nil {
				uploaded = append(uploaded, l.uploaded)
			}
			l.sized, l.uploaded = nil, nil
			busy = busy || l.busy
		}
		if len(sized) > 0 || len(uploaded) > 0 || !busy {
			return sized, uploaded, nil
		}
		select {
		case r := <-p.results:
			if err := r.record(); err != nil {
				return nil, nil, err
			}
		case <-ctx.Done():
			return nil, nil, fmt.Errorf("convert layers: %w", ctx.Err())
		}
		for drained := false; !drained; {
			select {
			case r := <-p.results:
				if err := r.record(); err != nil {
					return nil, nil, err
				}
			default:
				drained = true
			}
		}
	}
}

func (r layerResult) record() error {
	r.layer.busy = false
	if r.err == nil {
		r.done()
	}
	return r.err
}

func acquire(ctx context.Context, tokens chan struct{}) error {
	select {
	case tokens <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err() //nolint:wrapcheck // The caller names the step.
	}
}

var (
	exportedManifest = regexp.MustCompile(`^#\d+ exporting manifest (sha256:[0-9a-f]{64}) .*done$`)
	exportedConfig   = regexp.MustCompile(`^#\d+ exporting config sha256:[0-9a-f]{64} .*done$`)
)

func (p *layerPublish) convertBuiltSince(manifest string, buildStart time.Time) {
	ctx := p.aheadCtx
	p.preparing.Go(func() {
		layers, err := p.layersBuiltSince(manifest, buildStart)
		if err != nil {
			p.c.log.Warn("reading the exported image failed", "error", err)
			return
		}
		if len(layers) > 0 {
			p.logs.add(ctx, fmt.Sprintf("converting %d new layers while the image pushes", len(layers)))
		}
		for _, l := range layers {
			p.prepare(l.blob, l.diffID)
		}
	})
}

type madeLayer struct{ blob, diffID string }

func (p *layerPublish) layersBuiltSince(manifest string, buildStart time.Time) ([]madeLayer, error) {
	data, err := os.ReadFile(p.blobPath(manifest)) //nolint:gosec // A digest's path in the build's own store.
	if err != nil {
		return nil, fmt.Errorf("read the manifest: %w", err)
	}
	m, err := v1.ParseManifest(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("decode the manifest: %w", err)
	}
	data, err = os.ReadFile(p.blobPath(m.Config.Digest.String())) //nolint:gosec // As above.
	if err != nil {
		return nil, fmt.Errorf("read the image config: %w", err)
	}
	config, err := v1.ParseConfigFile(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("decode the image config: %w", err)
	}
	var created []time.Time
	for _, h := range config.History {
		if !h.EmptyLayer {
			created = append(created, h.Created.Time)
		}
	}
	if len(created) != len(m.Layers) || len(config.RootFS.DiffIDs) != len(m.Layers) {
		return nil, fmt.Errorf("the image config's history does not match its %d layers", len(m.Layers))
	}
	var layers []madeLayer
	for n, l := range m.Layers {
		if !created[n].Before(buildStart) {
			layers = append(layers, madeLayer{blob: l.Digest.String(), diffID: config.RootFS.DiffIDs[n].String()})
		}
	}
	return layers, nil
}

func (p *layerPublish) prepare(blob, diffID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.prepared[blob] != nil {
		return
	}
	l := &preparedLayer{done: make(chan struct{})}
	p.prepared[blob] = l
	p.preparing.Go(func() {
		defer close(l.done)
		l.converted, l.err = p.convert(p.aheadCtx, blob, diffID)
	})
}

func (p *layerPublish) converted(ctx context.Context, blob, diffID string) (*imagefs.ConvertedFile, error) {
	p.mu.Lock()
	l := p.prepared[blob]
	p.mu.Unlock()
	if l == nil {
		return p.convert(ctx, blob, diffID)
	}
	select {
	case <-l.done:
		return l.converted, l.err
	case <-ctx.Done():
		return nil, fmt.Errorf("convert layer %s: %w", blob, ctx.Err())
	}
}

func (p *layerPublish) blobPath(digest string) string {
	return filepath.Join(p.blobs, strings.TrimPrefix(digest, "sha256:"))
}

func (p *layerPublish) convert(ctx context.Context, blob, diffID string) (*imagefs.ConvertedFile, error) {
	if err := acquire(ctx, p.converting); err != nil {
		return nil, fmt.Errorf("convert layer %s: %w", blob, err)
	}
	defer func() { <-p.converting }()
	ref, err := name.NewDigest(p.build.GetPushRepository()+"@"+blob, p.options...)
	if err != nil {
		return nil, fmt.Errorf("layer %s: %w", blob, err)
	}
	start := time.Now()
	layerCtx, span := telemetry.Start(ctx, "agent.convert_layer", trace.WithAttributes(attribute.String(telemetry.AttrLayer, diffID)))
	var l *imagefs.ConvertedFile
	err = retryTransfer(layerCtx, func() error {
		var err error
		l, err = p.convertLayer(layerCtx, ref, diffID)
		return err
	})
	if err == nil {
		span.SetAttributes(attribute.Int64("lazycloud.bytes", l.DataBytes), attribute.Int("lazycloud.files", l.Entries))
	}
	telemetry.Fail(span, err)
	if err != nil {
		return nil, fmt.Errorf("convert layer %s: %w", blob, err)
	}
	p.logs.add(ctx, fmt.Sprintf("converted %s: %d files, %d MB stored, in %s",
		blob, l.Entries, l.DataBytes>>20, time.Since(start).Round(time.Millisecond)))
	return l, nil
}

func (p *layerPublish) convertLayer(ctx context.Context, ref name.Digest, diffID string) (*imagefs.ConvertedFile, error) {
	tarball, err := p.openLayer(ctx, ref)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tarball.Close() }()
	source := &sourceRead{r: tarball}
	l, err := imagefs.ConvertFile(ctx, source, p.dir, imagefs.Digest(diffID))
	// A stream the registry cut off reads as a truncated tar, but reading
	// it again can succeed.
	if err != nil && source.err != nil {
		return nil, fmt.Errorf("read layer: %w", source.err)
	}
	if errors.Is(err, imagefs.ErrInvalidLayer) {
		return nil, fmt.Errorf("%w: %w", errLayerContent, err)
	}
	return l, err //nolint:wrapcheck // The caller names the layer.
}

func (p *layerPublish) openLayer(ctx context.Context, ref name.Digest) (io.ReadCloser, error) {
	var layer v1.Layer
	path := p.blobPath(ref.DigestStr())
	if _, err := os.Stat(path); err == nil {
		layer, err = tarball.LayerFromFile(path)
		if err != nil {
			return nil, fmt.Errorf("read layer: %w", err)
		}
	} else {
		if layer, err = remote.Layer(ref, remote.WithContext(ctx), remote.WithAuth(p.auth)); err != nil {
			return nil, fmt.Errorf("read layer: %w", err)
		}
	}
	uncompressed, err := layer.Uncompressed()
	if err != nil {
		return nil, fmt.Errorf("read layer: %w", err)
	}
	return uncompressed, nil
}

func (p *layerPublish) close() {
	p.stopAhead()
	p.preparing.Wait()
	p.running.Wait()
	_ = os.RemoveAll(p.dir)
}

type sourceRead struct {
	r   io.Reader
	err error
}

func (s *sourceRead) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) && s.err == nil {
		s.err = err
	}
	return n, err //nolint:wrapcheck // A reader passes its source's errors.
}

func (p *layerPublish) upload(ctx context.Context, l *imagefs.ConvertedFile, u *hostproto.LayerUpload) (*hostproto.UploadedLayer, error) {
	if err := acquire(ctx, p.uploading); err != nil {
		return nil, fmt.Errorf("upload layer %s: %w", u.GetBlobDigest(), err)
	}
	defer func() { <-p.uploading }()
	start := time.Now()
	uploadCtx, span := telemetry.Start(ctx, "agent.upload_layer", trace.WithAttributes(
		attribute.String(telemetry.AttrLayer, u.GetDiffId()), attribute.Int64("lazycloud.bytes", l.DataBytes+int64(len(l.Index)))))
	etags, err := l.Upload(uploadCtx, p.c.a.http, u.GetDataPartUrls(), u.GetDataPartBytes(), u.GetIndexUrl(), retryTransfer)
	telemetry.Fail(span, err)
	if err != nil {
		return nil, fmt.Errorf("upload layer %s: %w", u.GetBlobDigest(), err)
	}
	p.logs.add(ctx, fmt.Sprintf("uploaded %s in %s", u.GetBlobDigest(), time.Since(start).Round(time.Millisecond)))
	return &hostproto.UploadedLayer{BlobDigest: u.GetBlobDigest(), PartEtags: etags}, nil
}
