//go:build hostruntime

package agenttest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/AmbientWare/lazycloud/internal/imagefs/imagefsproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs/imagefstest"
	"github.com/AmbientWare/lazycloud/internal/storage/storagetest"
)

// LayerPrefix is the key prefix of the layer pairs in the layer bucket; a
// layer's pair is under its diff ID's hex.
const LayerPrefix = "agent-test/layers/"

const grantLife = "12h"

// Images are a suite's images, each made the first time a test asks for it:
// a copy in a loopback registry the host pulls from, and its layers
// converted into a bucket with a grant of each. A run makes only the images
// its tests use, and the registry, the bucket and the converter only if it
// makes any.
type Images struct {
	ctx      context.Context
	platform v1.Platform
	registry func() (string, error)
	store    func() (layerStore, error)
	convert  func() (string, error)

	mu      sync.Mutex
	copies  map[string]func() (string, error)
	layers  map[string]func() ([]*imagefsproto.LayerGrant, error)
	closers []func(context.Context) error
}

type layerStore struct {
	endpoint, region, bucket, accessKeyID, secretAccessKey string
}

// NewImages returns no images yet. ctx bounds the making of each.
func NewImages(ctx context.Context, platform v1.Platform) *Images {
	i := &Images{
		ctx: ctx, platform: platform,
		copies: map[string]func() (string, error){},
		layers: map[string]func() ([]*imagefsproto.LayerGrant, error){},
	}
	i.registry = sync.OnceValues(func() (string, error) {
		address, stop, err := imagefstest.StartRegistry(ctx)
		if err != nil {
			return "", err
		}
		i.onClose(func(ctx context.Context) error {
			defer stop()
			return imagefstest.RemovePulled(ctx, address)
		})
		return address, nil
	})
	i.store = sync.OnceValues(func() (layerStore, error) {
		cfg, remove, err := storagetest.Open(ctx)
		if err != nil {
			return layerStore{}, err
		}
		i.onClose(func(ctx context.Context) error {
			if err := remove(ctx); err != nil {
				return fmt.Errorf("remove the test buckets: %w", err)
			}
			return nil
		})
		return layerStore{
			endpoint: cfg.Endpoint, region: cfg.Region, bucket: cfg.LayerBucket,
			accessKeyID: cfg.AccessKeyID, secretAccessKey: cfg.SecretAccessKey,
		}, nil
	})
	// The converter is its own program so that a test binary built with
	// the race detector converts without the instrumentation.
	i.convert = sync.OnceValues(func() (string, error) {
		dir, err := os.MkdirTemp("", "lcconvert")
		if err != nil {
			return "", fmt.Errorf("build the converter: %w", err)
		}
		i.onClose(func(context.Context) error { return os.RemoveAll(dir) })
		bin := filepath.Join(dir, "convert")
		build := exec.CommandContext(ctx, "go", "build", "-o", bin, "github.com/AmbientWare/lazycloud/internal/imagefs/imagefstest/convert")
		if out, err := build.CombinedOutput(); err != nil {
			return "", fmt.Errorf("build the converter: %w: %s", err, out)
		}
		return bin, nil
	})
	return i
}

func (i *Images) onClose(fn func(context.Context) error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.closers = append(i.closers, fn)
}

// Copy is the reference of the registry's copy of reference, which names
// its digest.
func (i *Images) Copy(reference string) (string, error) {
	i.mu.Lock()
	copied, ok := i.copies[reference]
	if !ok {
		copied = sync.OnceValues(func() (string, error) {
			registry, err := i.registry()
			if err != nil {
				return "", err
			}
			return imagefstest.Push(i.ctx, registry, reference, i.platform)
		})
		i.copies[reference] = copied
	}
	i.mu.Unlock()
	return copied()
}

// Layers are grants of reference's layers, base first, read from the layer
// bucket.
func (i *Images) Layers(reference string) ([]*imagefsproto.LayerGrant, error) {
	i.mu.Lock()
	layers, ok := i.layers[reference]
	if !ok {
		layers = sync.OnceValues(func() ([]*imagefsproto.LayerGrant, error) { return i.convertLayers(reference) })
		i.layers[reference] = layers
	}
	i.mu.Unlock()
	return layers()
}

// LayerBucket is the bucket the layers are converted into.
func (i *Images) LayerBucket() (string, error) {
	store, err := i.store()
	return store.bucket, err
}

func (i *Images) convertLayers(reference string) ([]*imagefsproto.LayerGrant, error) {
	store, err := i.store()
	if err != nil {
		return nil, err
	}
	bin, err := i.convert()
	if err != nil {
		return nil, err
	}
	convert := exec.CommandContext(i.ctx, bin,
		"-endpoint", store.endpoint, "-region", store.region, "-bucket", store.bucket, "-prefix", LayerPrefix, "-expires", grantLife, reference)
	convert.Env = append(os.Environ(), "AWS_ACCESS_KEY_ID="+store.accessKeyID, "AWS_SECRET_ACCESS_KEY="+store.secretAccessKey)
	out, err := convert.Output()
	if err != nil {
		return nil, fmt.Errorf("convert %s: %w", reference, imagefstest.WithStderr(err))
	}
	var encoded map[string][]json.RawMessage
	if err := json.Unmarshal(out, &encoded); err != nil {
		return nil, fmt.Errorf("read the grants of %s: %w", reference, err)
	}
	grants := make([]*imagefsproto.LayerGrant, 0, len(encoded[reference]))
	for _, raw := range encoded[reference] {
		grant := &imagefsproto.LayerGrant{}
		if err := protojson.Unmarshal(raw, grant); err != nil {
			return nil, fmt.Errorf("read a grant of %s: %w", reference, err)
		}
		grants = append(grants, grant)
	}
	if len(grants) == 0 {
		return nil, fmt.Errorf("%s converted to no layers", reference)
	}
	return grants, nil
}

// Close removes the registry with the images Docker holds from it, the
// bucket and the converter. Nothing depends on it: StartSuite clears what a
// run that never reached it left.
func (i *Images) Close(ctx context.Context) error {
	i.mu.Lock()
	closers := i.closers
	i.closers = nil
	i.mu.Unlock()
	var errs []error
	for _, fn := range closers {
		errs = append(errs, fn(ctx))
	}
	return errors.Join(errs...)
}
