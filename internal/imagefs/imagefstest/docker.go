package imagefstest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

// Load gives Docker reference for platform from the cache and returns the
// tag Docker holds it under, so a run never pulls it from its registry.
func Load(ctx context.Context, reference string, platform v1.Platform) (string, error) {
	ref, err := name.ParseReference(reference)
	if err != nil {
		return "", fmt.Errorf("parse %s: %w", reference, err)
	}
	digest, _ := ref.(name.Digest)
	repository := ref.Context().RepositoryStr()
	tag := "lazycloud-test/" + repository[strings.LastIndex(repository, "/")+1:] + ":" + strings.TrimPrefix(digest.DigestStr(), "sha256:")[:12]
	if exec.CommandContext(ctx, "docker", "image", "inspect", tag).Run() == nil {
		return tag, nil
	}
	img, err := Image(ctx, reference, platform)
	if err != nil {
		return "", err
	}
	tagged, err := name.NewTag(tag)
	if err != nil {
		return "", fmt.Errorf("tag %s: %w", tag, err)
	}
	var archive bytes.Buffer
	if err := tarball.Write(tagged, img, &archive); err != nil {
		return "", fmt.Errorf("archive %s: %w", reference, err)
	}
	load := exec.CommandContext(ctx, "docker", "load", "--quiet")
	load.Stdin = &archive
	if out, err := load.CombinedOutput(); err != nil {
		return "", fmt.Errorf("load %s into Docker: %w: %s", reference, err, out)
	}
	return tag, nil
}

// Push copies reference for platform from the cache into registry, a
// loopback registry over plain HTTP, under the same repository path and
// digest, and returns the copy's reference.
func Push(ctx context.Context, registry, reference string, platform v1.Platform) (string, error) {
	img, err := Image(ctx, reference, platform)
	if err != nil {
		return "", err
	}
	ref, err := name.ParseReference(reference)
	if err != nil {
		return "", fmt.Errorf("parse %s: %w", reference, err)
	}
	digest, err := img.Digest()
	if err != nil {
		return "", fmt.Errorf("digest %s: %w", reference, err)
	}
	copied, err := name.NewDigest(registry+"/"+ref.Context().RepositoryStr()+"@"+digest.String(), name.Insecure)
	if err != nil {
		return "", fmt.Errorf("name the copy of %s: %w", reference, err)
	}
	if err := remote.Write(copied, img, remote.WithContext(ctx)); err != nil {
		return "", fmt.Errorf("copy %s to %s: %w", reference, registry, err)
	}
	return copied.String(), nil
}

// RegistryImage is the registry StartRegistry runs.
const RegistryImage = "registry:3.1.2@sha256:ddf754342cfc8acc51a56d5d0ab6af06826461864460636d8bd5c546dab2a7b8"

// StartRegistry runs RegistryImage in Docker for this machine's platform
// and returns its address once it answers, and how to stop it.
func StartRegistry(ctx context.Context) (string, func(), error) {
	image, err := Load(ctx, RegistryImage, v1.Platform{OS: "linux", Architecture: runtime.GOARCH})
	if err != nil {
		return "", nil, err
	}
	out, err := exec.CommandContext(ctx, "docker", "run", "-d", "--rm", "--label", Label, "-p", "127.0.0.1::5000", image).Output()
	if err != nil {
		return "", nil, fmt.Errorf("start registry: %w", WithStderr(err))
	}
	id := strings.TrimSpace(string(out))
	stop := func() { _ = exec.CommandContext(context.WithoutCancel(ctx), "docker", "rm", "-f", id).Run() }
	port, err := exec.CommandContext(ctx, "docker", "port", id, "5000/tcp").Output()
	if err != nil {
		stop()
		return "", nil, fmt.Errorf("registry port: %w", WithStderr(err))
	}
	address := strings.TrimSpace(strings.Split(string(port), "\n")[0])
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		resp, err := http.Get("http://" + address + "/v2/") //nolint:noctx // Readiness probe of a local registry.
		if err == nil {
			_ = resp.Body.Close()
			return address, stop, nil
		}
		if time.Now().After(deadline) {
			stop()
			return "", nil, fmt.Errorf("registry did not start: %w", err)
		}
	}
}

// RemovePulled removes the images Docker holds from registry.
func RemovePulled(ctx context.Context, registry string) error {
	out, err := exec.CommandContext(ctx, "docker", "image", "ls", "--no-trunc", "--format", "{{.Repository}} {{.ID}}").Output()
	if err != nil {
		return fmt.Errorf("list images: %w", WithStderr(err))
	}
	removed := map[string]bool{}
	for line := range strings.Lines(string(out)) {
		repository, id, _ := strings.Cut(strings.TrimSpace(line), " ")
		if !strings.HasPrefix(repository, registry+"/") || removed[id] {
			continue
		}
		removed[id] = true
		if out, err := exec.CommandContext(ctx, "docker", "image", "rm", "-f", id).CombinedOutput(); err != nil {
			return fmt.Errorf("remove %s: %w: %s", repository, err, out)
		}
		if exec.CommandContext(ctx, "docker", "image", "inspect", id).Run() == nil {
			return fmt.Errorf("remove %s: it remains", repository)
		}
	}
	return nil
}

// WithStderr adds a failed command's standard error to err.
func WithStderr(err error) error {
	var exit *exec.ExitError
	if errors.As(err, &exit) && len(exit.Stderr) > 0 {
		return fmt.Errorf("%w: %s", err, bytes.TrimSpace(exit.Stderr))
	}
	return err
}

// Label is on every container a suite that runs on a host starts, the
// registries included; a suite's reset removes the containers with it.
const Label = "lazycloud.test"

// OCIRuntime is the OCI runtime tests run containers with:
// LAZYCLOUD_TEST_OCI_RUNTIME, or runc.
func OCIRuntime() string {
	if runtime := os.Getenv("LAZYCLOUD_TEST_OCI_RUNTIME"); runtime != "" {
		return runtime
	}
	return "runc"
}
