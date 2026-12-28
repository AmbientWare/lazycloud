package agent

import (
	"archive/zip"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/remotes"
	"github.com/containerd/containerd/v2/core/remotes/docker"
	remoteerrors "github.com/containerd/containerd/v2/core/remotes/errors"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/containerd/platforms"
	"github.com/distribution/reference"
	"github.com/moby/moby/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sync/singleflight"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs/layersource"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

const maxSourceBytes = 1 << 30

type sourceCache struct {
	dir   string
	http  *http.Client
	group singleflight.Group
}

func (s *sourceCache) fetch(ctx context.Context, src *hostproto.Source) (string, error) {
	digest := src.GetSha256()
	if !hostproto.IsSHA256(digest) {
		return "", fmt.Errorf("source digest %q is not a lowercase SHA-256", digest)
	}
	path := filepath.Join(s.dir, digest+".zip")
	_, err := shared(ctx, &s.group, digest, func() (struct{}, error) {
		if _, err := os.Stat(path); err == nil {
			return struct{}{}, nil
		}
		tmp, err := downloadFile(ctx, s.http, src.GetUrl(), digest, maxSourceBytes, s.dir, digest+".*.tmp")
		if err != nil {
			return struct{}{}, fmt.Errorf("download source: %w", err)
		}
		if err := os.Rename(tmp, path); err != nil {
			_ = os.Remove(tmp)
			return struct{}{}, fmt.Errorf("store source: %w", err)
		}
		return struct{}{}, nil
	})
	if err != nil {
		return "", fmt.Errorf("fetch source %s: %w", digest, err)
	}
	now := time.Now()
	_ = os.Chtimes(path, now, now)
	return path, nil
}

func shared[T any](ctx context.Context, group *singleflight.Group, key string, fn func() (T, error)) (T, error) {
	for {
		led := false
		v, err, _ := group.Do(key, func() (any, error) {
			led = true
			return fn()
		})
		if err != nil && !led && ctx.Err() == nil && endedByLeaderContext(err) {
			continue
		}
		result, _ := v.(T)
		return result, err
	}
}

func endedByLeaderContext(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// downloadStall is how long a download may deliver nothing before it is
// abandoned: a peer that stops sending never closes the connection.
const downloadStall = 30 * time.Second

var errDownloadStalled = errors.New("the download stalled")

type stallWatch struct {
	body  io.Reader
	timer *time.Timer
}

func (w *stallWatch) Read(p []byte) (int, error) {
	n, err := w.body.Read(p)
	if err != nil {
		w.timer.Stop()
	} else {
		w.timer.Reset(downloadStall)
	}
	return n, err
}

func fetchVerified(ctx context.Context, client *http.Client, url, digest string, limit int64, consume func(io.Reader) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	timer := time.AfterFunc(downloadStall, func() { cancel(errDownloadStalled) })
	defer timer.Stop()
	err := fetchWatched(ctx, client, url, digest, limit, timer, consume)
	if err != nil && errors.Is(context.Cause(ctx), errDownloadStalled) {
		return errDownloadStalled
	}
	return err
}

func fetchWatched(ctx context.Context, client *http.Client, url, digest string, limit int64, timer *time.Timer, consume func(io.Reader) error) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("URL: %w", err)
	}
	response, err := client.Do(request)
	if err != nil {
		return telemetry.RedactURL(err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", response.StatusCode)
	}
	hash := sha256.New()
	limited := &io.LimitedReader{R: &stallWatch{body: response.Body, timer: timer}, N: limit + 1}
	if err := consume(io.TeeReader(limited, hash)); err != nil {
		return err
	}
	if _, err := io.Copy(hash, limited); err != nil {
		return fmt.Errorf("read: %w", err)
	}
	if limited.N == 0 {
		return fmt.Errorf("body exceeds %d bytes", limit)
	}
	if got := hex.EncodeToString(hash.Sum(nil)); got != digest {
		return fmt.Errorf("digest mismatch: got %s, want %s", got, digest)
	}
	return nil
}

func downloadFile(ctx context.Context, client *http.Client, url, digest string, limit int64, dir, pattern string) (string, error) {
	file, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", fmt.Errorf("create the download: %w", err)
	}
	err = fetchVerified(ctx, client, url, digest, limit, func(body io.Reader) error {
		if _, err := io.Copy(file, body); err != nil {
			return fmt.Errorf("write the download: %w", err)
		}
		return nil
	})
	if closeErr := file.Close(); err == nil && closeErr != nil {
		err = fmt.Errorf("write the download: %w", closeErr)
	}
	if err != nil {
		_ = os.Remove(file.Name())
		return "", err
	}
	return file.Name(), nil
}

func extractWorkspace(archive, dir string) error {
	source, err := openSource(archive)
	if err != nil {
		return err
	}
	defer source.close()
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("clear workspace: %w", err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create workspace: %w", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("open workspace: %w", err)
	}
	defer func() { _ = root.Close() }()
	for _, name := range source.names {
		if entry := source.entries[name]; entry.Comment != removedComment {
			if err := extract(root, name, entry, writeNew); err != nil {
				return err
			}
		}
	}
	return nil
}

type sourceArchive struct {
	reader  *zip.ReadCloser
	names   []string
	entries map[string]*zip.File
}

func (s *sourceArchive) close() { _ = s.reader.Close() }

func (s *sourceCache) open(ctx context.Context, src *hostproto.Source) (*sourceArchive, error) {
	archive, err := s.fetch(ctx, src)
	if err != nil {
		return nil, err
	}
	return openSource(archive)
}

func openSource(archive string) (*sourceArchive, error) {
	reader, err := zip.OpenReader(archive)
	if err != nil {
		return nil, fmt.Errorf("open source archive: %w", err)
	}
	s := &sourceArchive{reader: reader, entries: make(map[string]*zip.File, len(reader.File))}
	if err := s.index(); err != nil {
		s.close()
		return nil, err
	}
	return s, nil
}

// index checks the sizes the entries state; the zip reader refuses an entry
// that holds more.
func (s *sourceArchive) index() error {
	var unpacked uint64
	for _, entry := range s.reader.File {
		unpacked += min(entry.UncompressedSize64, hostproto.MaxUnpackedSource+1)
	}
	if why := hostproto.RefuseSource(len(s.reader.File), unpacked); why != "" {
		return tell(relayed(why), nil)
	}
	for _, entry := range s.reader.File {
		name := filepath.Clean(filepath.FromSlash(entry.Name))
		switch mode := entry.Mode(); {
		case !filepath.IsLocal(name):
			return fmt.Errorf("source archive entry %q escapes the workspace", entry.Name)
		case !mode.IsDir() && !mode.IsRegular():
			return fmt.Errorf("source archive entry %q is not a regular file", entry.Name)
		case s.entries[name] != nil:
			return fmt.Errorf("source archive holds %q twice", entry.Name)
		}
		s.names, s.entries[name] = append(s.names, name), entry
	}
	return nil
}

func extract(root *os.Root, name string, entry *zip.File, write func(*os.Root, string, fs.FileMode, io.Reader) error) error {
	if entry.Mode().IsDir() {
		if err := root.MkdirAll(name, 0o755); err != nil {
			return fmt.Errorf("extract %s: %w", name, err)
		}
		return nil
	}
	perm := fs.FileMode(0o644)
	if entry.Mode()&0o111 != 0 {
		perm = 0o755
	}
	content, err := entry.Open()
	if err != nil {
		return fmt.Errorf("extract %s: %w", name, err)
	}
	defer func() { _ = content.Close() }()
	if err := write(root, name, perm, content); err != nil {
		return fmt.Errorf("extract %s: %w", name, err)
	}
	return nil
}

func writeNew(root *os.Root, name string, perm fs.FileMode, content io.Reader) error {
	if parent := filepath.Dir(name); parent != "." {
		if err := root.MkdirAll(parent, 0o755); err != nil {
			return fmt.Errorf("create directory: %w", err)
		}
	}
	file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return fmt.Errorf("create: %w", err)
	}
	if _, err := io.Copy(file, content); err != nil {
		_ = file.Close()
		return fmt.Errorf("copy: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close: %w", err)
	}
	return nil
}

type imageCache struct {
	containerd *containerd.Client
	docker     *client.Client
	group      singleflight.Group
}

func newImageCache(ctrd *containerd.Client, docker *client.Client, databaseHost bool) *imageCache {
	if databaseHost {
		return &imageCache{docker: docker}
	}
	return &imageCache{containerd: ctrd}
}

func (c *imageCache) ensure(ctx context.Context, image string, auth *hostproto.RegistryAuth, platform string) (bool, error) {
	named, err := reference.ParseDockerRef(image)
	if err != nil {
		return false, tell(reasonf("image %q is not a valid image reference", image), err)
	}
	ref := named.String()
	if c.docker != nil {
		return shared(ctx, &c.group, ref, func() (bool, error) { return c.pullWhole(ctx, ref, auth, platform) })
	}
	matcher := platforms.Default()
	opts := []containerd.RemoteOpt{
		containerd.WithPullUnpack,
		containerd.WithPullSnapshotter(layersource.Snapshotter),
		containerd.WithResolver(registryResolver(reference.Domain(named), auth)),
		containerd.WithImageHandlerWrapper(markLayersLazy),
	}
	if platform != "" {
		p, err := imagePlatform(platform)
		if err != nil {
			return false, err
		}
		matcher = platforms.Only(p)
		opts = append(opts, containerd.WithPlatform(platform))
	}
	return shared(ctx, &c.group, ref, func() (bool, error) {
		if img, err := c.containerd.GetImage(ctx, ref); err == nil {
			unpacked, err := containerd.NewImageWithPlatform(c.containerd, img.Metadata(), matcher).IsUnpacked(ctx, layersource.Snapshotter)
			if err != nil {
				return false, fmt.Errorf("inspect image %s: %w", ref, err)
			}
			if unpacked {
				return false, nil
			}
		} else if !cerrdefs.IsNotFound(err) {
			return false, fmt.Errorf("inspect image %s: %w", ref, err)
		}
		if _, err := c.containerd.Pull(ctx, ref, opts...); err != nil {
			return false, pullError(ref, platform, err)
		}
		return true, nil
	})
}

func pullError(ref, platform string, err error) error {
	err = fmt.Errorf("pull image %s: %w", ref, err)
	var refused remoteerrors.ErrUnexpectedStatus
	switch {
	case cerrdefs.IsNotFound(err):
		return tell(reasonf("image %s for %s was not found in its registry", ref, cmp.Or(platform, platforms.DefaultString())), err)
	case cerrdefs.IsUnauthorized(err), cerrdefs.IsPermissionDenied(err), errors.Is(err, docker.ErrInvalidAuthorization),
		errors.As(err, &refused) && (refused.StatusCode == http.StatusUnauthorized || refused.StatusCode == http.StatusForbidden):
		return tell(reasonf("the registry refused to serve image %s; check that it exists and that its credentials can pull it", ref), err)
	default:
		return tell(reasonf("the machine could not pull image %s", ref), err)
	}
}

func imagePlatform(platform string) (ocispec.Platform, error) {
	p, err := platforms.Parse(platform)
	if err != nil {
		return ocispec.Platform{}, fmt.Errorf("image platform %q: %w", platform, err)
	}
	return p, nil
}

func (c *imageCache) pullWhole(ctx context.Context, ref string, auth *hostproto.RegistryAuth, platform string) (bool, error) {
	options := client.ImagePullOptions{}
	if platform != "" {
		p, err := imagePlatform(platform)
		if err != nil {
			return false, err
		}
		options.Platforms = []ocispec.Platform{p}
	}
	if _, err := c.docker.ImageInspect(ctx, ref); err == nil {
		return false, nil
	} else if !cerrdefs.IsNotFound(err) {
		return false, fmt.Errorf("inspect image %s: %w", ref, err)
	}
	login, err := encodeLogin(auth)
	if err != nil {
		return false, err
	}
	options.RegistryAuth = login
	pull, err := c.docker.ImagePull(ctx, ref, options)
	if err != nil {
		return false, pullError(ref, platform, err)
	}
	if err := pull.Wait(ctx); err != nil {
		return false, pullError(ref, platform, err)
	}
	return true, nil
}

func markLayersLazy(h images.Handler) images.Handler {
	return images.HandlerFunc(func(ctx context.Context, desc ocispec.Descriptor) ([]ocispec.Descriptor, error) {
		children, err := h.Handle(ctx, desc)
		if err != nil || !images.IsManifestType(desc.MediaType) {
			return children, err //nolint:wrapcheck // containerd's handler error
		}
		for i := range children {
			if images.IsLayerType(children[i].MediaType) {
				annotations := maps.Clone(children[i].Annotations)
				if annotations == nil {
					annotations = make(map[string]string, 1)
				}
				annotations[layersource.LazyLabel] = "true"
				children[i].Annotations = annotations
			}
		}
		return children, nil
	})
}

func registryResolver(domain string, auth *hostproto.RegistryAuth) remotes.Resolver {
	hosts := map[string]bool{domain: true}
	if domain == "docker.io" {
		hosts["registry-1.docker.io"] = true
	}
	creds := func(host string) (string, string, error) {
		if auth == nil || !hosts[host] {
			return "", "", nil
		}
		if token := auth.GetIdentityToken(); token != "" {
			return "", token, nil
		}
		return auth.GetUsername(), auth.GetPassword(), nil
	}
	return docker.NewResolver(docker.ResolverOptions{Hosts: docker.ConfigureDefaultRegistries(
		docker.WithAuthorizer(docker.NewDockerAuthorizer(docker.WithAuthCreds(creds))),
		docker.WithPlainHTTP(docker.MatchLocalhost),
	)})
}
