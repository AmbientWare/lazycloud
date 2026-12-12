package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/moby/moby/api/pkg/authconfig"
	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/jsonstream"
	"github.com/moby/moby/api/types/registry"
	"github.com/moby/moby/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sys/unix"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

const maxPublishes = 2

const unlimitedDiskArchiveBytes = 64 << 30

func (a *Agent) publishFilesystem(request *hostproto.PublishFilesystem) {
	if !isUUID(request.GetRequestId()) {
		a.log.Warn("ignoring a filesystem publish with an invalid id", "request_id", request.GetRequestId())
		return
	}
	key := "filesystem:" + request.GetRequestId()
	if !a.claimOperation(key) {
		return
	}
	a.goOwned(func(ctx context.Context) {
		defer a.releaseOperation(key)
		deadline := hostDeadline(request.GetDeadline().AsTime(), request.GetDeadline() != nil)
		work, cancel := context.WithDeadline(ctx, deadline)
		reference, architecture, err := a.pushFilesystem(work, request)
		cancel()
		result := &hostproto.CompleteFilesystemImageRequest{ContainerId: request.GetContainerId(), RequestId: request.GetRequestId(),
			Reference: reference, Architecture: architecture}
		if err != nil {
			result = &hostproto.CompleteFilesystemImageRequest{ContainerId: request.GetContainerId(), RequestId: request.GetRequestId(), Failure: string(reasonOf(err, "the machine could not save the container's filesystem"))}
			a.log.Warn("filesystem publish failed", "container_id", request.GetContainerId(), "request_id", request.GetRequestId(), "error", err)
		}
		a.deliver(ctx, deadline, "filesystem image", func(ctx context.Context) error {
			_, err := a.payload.CompleteFilesystemImage(ctx, result)
			return err
		})
	})
}

func (a *Agent) pushFilesystem(ctx context.Context, request *hostproto.PublishFilesystem) (string, string, error) {
	c := a.lookup(request.GetContainerId())
	if c == nil || !c.reachable() {
		return "", "", errors.New("the container does not run on this host")
	}
	select {
	case a.publishes <- struct{}{}:
		defer func() { <-a.publishes }()
	case <-ctx.Done():
		return "", "", fmt.Errorf("wait for a publish slot: %w", ctx.Err())
	}
	inspect, err := a.docker.ContainerInspect(ctx, c.dockerName(), client.ContainerInspectOptions{})
	if err != nil {
		return "", "", fmt.Errorf("inspect container: %w", err)
	}
	source, err := a.docker.ImageInspect(ctx, inspect.Container.Image)
	if err != nil {
		return "", "", fmt.Errorf("inspect the container's image: %w", err)
	}
	var changes []string
	if config := source.Config; config != nil {
		if changes, err = imageChanges(config.Env, config.WorkingDir, config.Entrypoint, config.Cmd, config.User); err != nil {
			return "", "", err
		}
	}

	tarRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://container/filesystem", nil)
	if err != nil {
		return "", "", fmt.Errorf("filesystem request: %w", err)
	}
	response, err := (&http.Client{Transport: c.control}).Do(tarRequest)
	if err != nil {
		return "", "", fmt.Errorf("read the container's filesystem: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(response.Body, maxPortErrorBytes))
		return "", "", fmt.Errorf("read the container's filesystem: %s %s", response.Status, strings.TrimSpace(string(body)))
	}

	tag := request.GetRepository() + ":fs-" + request.GetRequestId()
	began := time.Now()
	archive := &countingReader{r: response.Body, max: c.archiveBound(inspect.Container.HostConfig)}
	imported, err := a.docker.ImageImport(ctx, client.ImageImportSource{Source: archive, SourceName: "-"}, tag, client.ImageImportOptions{
		Changes:  changes,
		Message:  "lazycloud filesystem of container " + c.id,
		Platform: ocispec.Platform{OS: source.Os, Architecture: source.Architecture, Variant: source.Variant},
	})
	if err != nil {
		return "", "", fmt.Errorf("import filesystem: %w", err)
	}
	err = readJSONStream(imported)
	_ = imported.Close()
	if err != nil {
		return "", "", fmt.Errorf("import filesystem: %w", err)
	}
	defer func() {
		if _, err := a.docker.ImageRemove(context.WithoutCancel(ctx), tag, client.ImageRemoveOptions{PruneChildren: true}); err != nil {
			a.log.Warn("removing a pushed filesystem image failed", "image", tag, "error", err)
		}
	}()

	login, err := encodeLogin(request.GetRegistryAuth())
	if err != nil {
		return "", "", err
	}
	importedAt := time.Now()
	pushed, err := a.docker.ImagePush(ctx, tag, client.ImagePushOptions{RegistryAuth: login})
	if err != nil {
		return "", "", fmt.Errorf("push %s: %w", tag, err)
	}
	defer func() { _ = pushed.Close() }()
	for message, err := range pushed.JSONMessages(ctx) {
		if err != nil {
			return "", "", fmt.Errorf("push %s: %w", tag, err)
		}
		if message.Error != nil {
			return "", "", fmt.Errorf("push %s: %w", tag, message.Error)
		}
	}
	// The push output names the digest only on some Docker versions; the
	// registry is the authority on what the tag now points to.
	pushedAt, err := a.docker.DistributionInspect(ctx, tag, client.DistributionInspectOptions{EncodedRegistryAuth: login})
	if err != nil {
		return "", "", fmt.Errorf("read the pushed digest of %s: %w", tag, err)
	}
	digest := pushedAt.Descriptor.Digest.String()
	if !strings.HasPrefix(digest, "sha256:") {
		return "", "", fmt.Errorf("push %s: the registry reported no digest", tag)
	}
	a.log.Info("filesystem image published", "container_id", c.id, "archive_bytes", archive.n,
		"import_ms", importedAt.Sub(began).Milliseconds(), "push_ms", time.Since(importedAt).Milliseconds())
	return request.GetRepository() + "@" + digest, source.Architecture, nil
}

// encodeLogin is auth as Docker takes it on a push; nil is anonymous, an
// empty login, since the Docker hosts run refuses a push without one.
func encodeLogin(auth *hostproto.RegistryAuth) (string, error) {
	encoded, err := authconfig.Encode(registry.AuthConfig{
		Username: auth.GetUsername(), Password: auth.GetPassword(), IdentityToken: auth.GetIdentityToken(),
	})
	if err != nil {
		return "", fmt.Errorf("encode registry login: %w", err)
	}
	return encoded, nil
}

// archiveBound is the most a container's filesystem archive may hold: its
// disk limit, its disks, and its workspace where the host keeps that, which
// the disk limit does not count.
func (c *container) archiveBound(host *containertypes.HostConfig) int64 {
	bound := int64(unlimitedDiskArchiveBytes)
	if host != nil {
		if size, err := strconv.ParseInt(host.StorageOpt["size"], 10, 64); err == nil && size > 0 {
			bound = size
		}
		for _, m := range host.Mounts {
			if m.Target == containerWorkspace {
				bound += archivedBytes(m.Source)
			}
		}
	}
	c.disks.mu.Lock()
	defer c.disks.mu.Unlock()
	for _, d := range c.disks.disks {
		var fs unix.Statfs_t
		if err := unix.Statfs(c.a.diskMount(c.id, d.Name), &fs); err == nil {
			bound += statfsBytes(&fs)
		}
	}
	return bound
}

// archiveEntryBytes allows for an entry's header, its padding and a long
// name's or an attribute's extended record.
const archiveEntryBytes = 4 << 10

// archivedBytes is the room a directory takes in an archive, counted by what
// each entry stores, so a sparse file adds what it holds and not its length.
func archivedBytes(dir string) int64 {
	var total int64
	_ = filepath.WalkDir(dir, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // what cannot be read is not archived either
		}
		total += archiveEntryBytes
		if info, err := entry.Info(); err == nil {
			if stat, ok := info.Sys().(*syscall.Stat_t); ok {
				total += stat.Blocks * 512
			}
		}
		return nil
	})
	return total
}

var errArchiveTooLarge = errors.New("the filesystem archive is larger than the container's disks")

type countingReader struct {
	r   io.Reader
	n   int64
	max int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	if c.n > c.max {
		return n, errArchiveTooLarge
	}
	return n, err
}

func imageChanges(environment []string, workingDir string, entrypoint, cmd []string, user string) ([]string, error) {
	var changes []string
	env := map[string]string{}
	for _, entry := range environment {
		key, value, _ := strings.Cut(entry, "=")
		if !strings.ContainsAny(value, "\r\n") {
			env[key] = value
		}
	}
	for _, key := range slices.Sorted(maps.Keys(env)) {
		changes = append(changes, "ENV "+key+"="+dockerfileQuote(env[key]))
	}
	if workingDir != "" {
		changes = append(changes, "WORKDIR "+workingDir)
	}
	for _, exec := range []struct {
		instruction string
		args        []string
	}{{"ENTRYPOINT", entrypoint}, {"CMD", cmd}} {
		if len(exec.args) == 0 {
			continue
		}
		encoded, err := json.Marshal(exec.args)
		if err != nil {
			return nil, fmt.Errorf("encode %s: %w", exec.instruction, err)
		}
		changes = append(changes, exec.instruction+" "+string(encoded))
	}
	if user != "" {
		changes = append(changes, "USER "+user)
	}
	return changes, nil
}

func dockerfileQuote(value string) string {
	replacer := strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`)
	return `"` + replacer.Replace(value) + `"`
}

func readJSONStream(r io.Reader) error {
	decoder := json.NewDecoder(r)
	for {
		var message jsonstream.Message
		err := decoder.Decode(&message)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read progress: %w", err)
		}
		if message.Error != nil {
			return message.Error
		}
	}
}

func statfsBytes(st *unix.Statfs_t) int64 {
	if st.Bsize <= 0 || st.Blocks > math.MaxInt64 {
		return math.MaxInt64
	}
	blocks := int64(st.Blocks)
	if blocks > math.MaxInt64/st.Bsize {
		return math.MaxInt64
	}
	return blocks * st.Bsize
}
