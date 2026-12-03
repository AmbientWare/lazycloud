package agent

import (
	"errors"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

func pushLayer(t *testing.T) (string, v1.Layer) {
	t.Helper()
	server := httptest.NewServer(registry.New())
	t.Cleanup(server.Close)
	repository := strings.TrimPrefix(server.URL, "http://") + "/lazycloud/images"
	repo, err := name.NewRepository(repository, name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	layer, err := random.Layer(1024, types.DockerLayer)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.WriteLayer(repo, layer, remote.WithContext(t.Context())); err != nil {
		t.Fatal(err)
	}
	return repository, layer
}

func TestHostErrorsAreNotLayerContent(t *testing.T) {
	t.Parallel()
	repository, layer := pushLayer(t)
	digest, err := layer.Digest()
	if err != nil {
		t.Fatal(err)
	}
	ref, err := name.NewDigest(repository+"@"+digest.String(), name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	diffID, err := layer.DiffID()
	if err != nil {
		t.Fatal(err)
	}

	missing := &layerPublish{dir: filepath.Join(t.TempDir(), "gone"), auth: authn.Anonymous}
	if _, err := missing.convertLayer(t.Context(), ref, diffID.String()); err == nil || errors.Is(err, errLayerContent) {
		t.Fatalf("an unwritable data directory gave %v, want a host error", err)
	}
	mismatched := &layerPublish{dir: t.TempDir(), auth: authn.Anonymous}
	if _, err := mismatched.convertLayer(t.Context(), ref, "sha256:"+strings.Repeat("0", 64)); !errors.Is(err, errLayerContent) {
		t.Fatalf("a layer that is not its config's diff_id gave %v, want its content refused", err)
	}
}
