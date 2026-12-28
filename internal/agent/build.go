package agent

import (
	"bufio"
	"cmp"
	"context"
	"debug/elf"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/AmbientWare/lazycloud/internal/hostproto"

	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/platformimages"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

const labelBuildHost = "lazycloud.build-host-id"

// buildNetworkName names the agent's build network and its bridge device,
// which Linux holds to fifteen bytes.
const buildNetworkName = "lazycloud-build"

const (
	buildContextDir    = "/build/context"
	buildDockerfileDir = "/build/dockerfile"
	buildOutDir        = "/build/out"
	buildDockerConfig  = "/build/docker"
	buildSecretsDir    = "/build/secrets"
	buildCDIDir        = "/build/cdi"
	buildCacheDir      = "/build/cache"
)

const layerCompression = "zstd"

const builderHostFailed = "75"

const imagePushed = "lazycloud: image pushed; exporting the build cache"

const (
	builderStartDaemon = `addr=unix://$XDG_RUNTIME_DIR/buildkit/buildkitd.sock
rootlesskit buildkitd --root ` + buildCacheDir + `/buildkit --addr "$addr" ${BUILDKITD_FLAGS:-} >/tmp/buildkitd.log 2>&1 &
daemon=$!
`
	builderPruneOnExit = `trap 'status=$?; buildctl --addr "$addr" prune --keep-storage ` + buildStateKeepMB + ` >/dev/null 2>&1 || true; kill $daemon 2>/dev/null || true; wait $daemon 2>/dev/null || true; exit $status' EXIT
`
	builderAwaitDaemon = `tries=0
until buildctl --addr "$addr" debug workers >/dev/null 2>&1; do
  tries=$((tries + 1))
  if [ $tries -gt 200 ] || ! kill -0 $daemon 2>/dev/null; then
    echo "BuildKit did not start:" >&2
    cat /tmp/buildkitd.log >&2
    exit ` + builderHostFailed + `
  fi
  sleep 0.05
done
`
	builderRequireOverlayfs = `snapshotter=$(buildctl --addr "$addr" debug workers --verbose | sed -n 's/.*worker\.snapshotter:[[:space:]]*//p')
if [ "$snapshotter" != overlayfs ]; then
  echo "BuildKit chose the ${snapshotter:-unknown} snapshotter; builds need overlayfs on the build cache's filesystem" >&2
  cat /tmp/buildkitd.log >&2
  exit ` + builderHostFailed + `
fi
`
	builderOpenContentStoreToAgent = `chmod 0711 ` + buildCacheDir + `/buildkit ` + buildCacheDir + `/buildkit/runc-overlayfs
`
	builderBuildAndPush = `buildctl --addr "$addr" "$@" --progress plain --output "$LAZYCLOUD_IMAGE_OUTPUT" --metadata-file ` + buildOutDir + `/metadata.json
echo "` + imagePushed + `"
`
	builderExportCache = `if [ -n "$LAZYCLOUD_CACHE_EXPORT" ]; then
  buildctl --addr "$addr" "$@" --progress quiet --export-cache "$LAZYCLOUD_CACHE_EXPORT"
fi
`
)

const builderScript = "set -eu\n" + builderStartDaemon + builderPruneOnExit + builderAwaitDaemon + builderRequireOverlayfs +
	builderOpenContentStoreToAgent + builderBuildAndPush + builderExportCache

const (
	buildTail = 20
)

func (a *Agent) startBuild(spec *hostproto.StartContainer) {
	id := spec.GetContainerId()
	a.mu.Lock()
	c, known := a.containers[id]
	if !known {
		c = a.newContainer(id, "", 1, nil, hostproto.ContainerPhase_CONTAINER_PHASE_PREPARING)
		c.isBuild = true
		a.containers[id] = c
	}
	a.mu.Unlock()
	c.report()
	if !known && a.cfg.DatabaseHost {
		c.exited(c.buildStartFailure(errWorkloadOnDatabaseHost))
		return
	}
	if !known {
		a.goOwned(func(ctx context.Context) {
			c.runBuild(ctx, spec)
			a.buildCaches.evict(ctx)
		})
	}
}

func (c *container) runBuild(ctx context.Context, spec *hostproto.StartContainer) {
	build := spec.GetBuild()
	began := time.Now()
	logs := newBuildLogs(c.a.payload, c.id, c.log)
	c.goWork(logs.run)
	work, cancel := context.WithDeadline(c.work, build.GetDeadline().AsTime())
	defer cancel()
	work, span := telemetry.StartIn(work, c.a.tracer(), spec.GetTraceparent(), "agent.build", trace.WithAttributes(
		telemetry.Container(c.id), telemetry.Host(c.a.identity.HostID), attribute.String(telemetry.AttrBuild, build.GetBuildId()),
		attribute.Int("lazycloud.attempt", int(build.GetAttempt()))))
	defer span.End()

	exit := c.buildAndPublish(ctx, work, spec, logs, began)
	if exit == nil {
		return
	}
	span.SetAttributes(attribute.String("lazycloud.exit", exit.GetMessage()))
	logs.waitFlushed(c.work, logs.mark()) //nolint:contextcheck // output lives as long as the container's work
	c.exited(exit)
}

func (c *container) buildAndPublish(ctx, work context.Context, spec *hostproto.StartContainer, logs buildLogs, began time.Time) *hostproto.ContainerExit {
	build := spec.GetBuild()
	cache, err := c.a.buildCaches.acquire(work, build.GetCacheWorkspaceId())
	if err != nil {
		return c.buildStartFailure(err)
	}
	defer c.a.buildCaches.release(ctx, cache)
	layers, err := c.newBuildLayers(work, build, cache, logs)
	if err != nil {
		return c.buildStartFailure(err)
	}
	defer layers.close()
	var early sync.WaitGroup
	publish := func(outcome *hostproto.CompleteImageBuildRequest) {
		publishCtx, publish := telemetry.Start(work, "agent.build_publish")
		c.publishBuild(trace.ContextWithSpan(ctx, publish), publishCtx, layers, outcome, logs)
		publish.End()
	}
	exported := func(manifest string) { layers.convertBuiltSince(manifest, began) } //nolint:contextcheck // Conversions ahead run within the publish's own context.
	result := c.runBuilder(work, spec, cache, logs, exported, func(pushed *hostproto.CompleteImageBuildRequest) {
		early.Go(func() { publish(pushed) })
	})
	early.Wait()
	if ctx.Err() != nil {
		return nil
	}
	if result.report != nil && !c.isStopping() {
		publish(result.report)
	}
	return result.exit
}

func (c *container) newBuildLayers(ctx context.Context, build *hostproto.ImageBuild, cache string, logs buildLogs) (*layerPublish, error) {
	if err := os.MkdirAll(c.dir, 0o755); err != nil {
		return nil, fmt.Errorf("create the build directory: %w", err)
	}
	dir, err := os.MkdirTemp(c.dir, "layers")
	if err != nil {
		return nil, fmt.Errorf("create the layer directory: %w", err)
	}
	blobs := filepath.Join(cache, "buildkit", "runc-overlayfs", "content", "blobs", "sha256")
	return newLayerPublish(ctx, c, build, dir, blobs, logs), nil
}

type builderResult struct {
	report *hostproto.CompleteImageBuildRequest
	exit   *hostproto.ContainerExit
}

type pushClaim struct {
	once   sync.Once
	byPush bool
}

func (p *pushClaim) claimPushed(report func()) {
	p.once.Do(func() {
		p.byPush = true
		report()
	})
}

func (p *pushClaim) claimedByPush() bool {
	p.once.Do(func() {})
	return p.byPush
}

func (c *container) runBuilder(ctx context.Context, spec *hostproto.StartContainer, cache string, logs buildLogs,
	exported func(manifest string), reportPushed func(*hostproto.CompleteImageBuildRequest),
) builderResult {
	build := spec.GetBuild()
	exited := func(exit *hostproto.ContainerExit) builderResult { return builderResult{exit: exit} }
	logs.add(ctx, "preparing build container")
	began := time.Now()
	defer func() { _ = os.RemoveAll(filepath.Join(c.dir, "secrets")) }()
	if err := telemetry.Step(ctx, "agent.build_prepare", func(ctx context.Context) error {
		builder, err := c.a.platformImage(ctx, platformimages.Builder)
		if err != nil {
			return err
		}
		if err := c.prepareBuildFiles(ctx, build); err != nil {
			return err
		}
		var gpu *buildGPU
		if n := int(spec.GetResources().GetGpuCount()); n > 0 {
			gpus, err := c.a.gpus.allocate(c.id, n)
			if err != nil {
				return err
			}
			if gpu, err = writeBuildCDI(ctx, filepath.Join(c.dir, "cdi"), gpus); err != nil {
				return err
			}
		}
		return c.a.createBuilder(ctx, c, builder, spec, cache, gpu)
	}); err != nil {
		return exited(c.buildStartFailure(err))
	}
	c.mu.Lock()
	c.started = true
	c.phase = hostproto.ContainerPhase_CONTAINER_PHASE_READY
	c.mu.Unlock()
	c.report()
	ctx, run := telemetry.Start(ctx, "agent.build_run")
	defer run.End()
	c.log.Info("build container started", "build_id", build.GetBuildId(), "attempt", build.GetAttempt(), "prepare_ms", time.Since(began).Milliseconds())

	var claim pushClaim
	defer claim.claimedByPush()
	metadata := filepath.Join(c.dir, "out", "metadata.json")
	manifest := ""
	host, _, _ := strings.Cut(build.GetPushRepository(), "/")
	registry := registryFailures{registry: host + "/", steps: map[string]string{}}
	tail := c.a.followBuildOutput(ctx, c.dockerName(), logs, func(line string) {
		registry.read(line)
		if m := exportedManifest.FindStringSubmatch(line); m != nil {
			manifest = m[1]
			return
		}
		if manifest != "" && exportedConfig.MatchString(line) {
			exported(manifest)
			manifest = ""
			return
		}
		if line != imagePushed || c.isStopping() {
			return
		}
		digest, err := readBuildDigest(metadata)
		if err != nil {
			c.log.Warn("the builder pushed an image whose metadata is unreadable", "error", err)
			return
		}
		claim.claimPushed(func() {
			logs.add(ctx, "pushed "+build.GetPushRepository()+"@"+digest)
			reportPushed(pushedBuild(c.id, digest))
		})
	})
	if err := c.a.waitNotRunning(ctx, c.dockerName()); err != nil {
		_ = c.a.stopDocker(context.WithoutCancel(ctx), c.dockerName(), 0)
		if c.isStopping() {
			return exited(&hostproto.ContainerExit{Reason: hostproto.ExitReason_EXIT_REASON_STOPPED, Message: "build stopped"})
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			lines := tail()
			exit := &hostproto.ContainerExit{Reason: hostproto.ExitReason_EXIT_REASON_STOPPED, Message: "the build did not finish before its deadline"}
			if claim.claimedByPush() {
				exit.Message = "the build cache export did not finish before the build's deadline"
				return exited(exit)
			}
			return builderResult{report: failedBuild(c.id, exit.Message, lines), exit: exit}
		}
		c.log.Warn("waiting for the builder failed", "error", err)
		return exited(&hostproto.ContainerExit{Reason: hostproto.ExitReason_EXIT_REASON_CRASHED, Message: "the machine lost track of the build"})
	}
	state, err := c.a.exitState(context.WithoutCancel(ctx), c.dockerName())
	if err != nil {
		c.log.Warn("reading the builder's exit failed", "error", err)
		return exited(&hostproto.ContainerExit{Reason: hostproto.ExitReason_EXIT_REASON_CRASHED, Message: "the machine could not read how the build ended"})
	}
	lines := tail()
	exit := &hostproto.ContainerExit{Reason: hostproto.ExitReason_EXIT_REASON_STOPPED, ExitCode: arith.ClampInt32(state.ExitCode)}
	switch {
	case state.OOMKilled:
		exit.Reason, exit.Message = hostproto.ExitReason_EXIT_REASON_OUT_OF_MEMORY, "the builder ran out of memory"
		return exited(exit)
	case claim.claimedByPush():
		exit.Message = "build finished"
		if state.ExitCode != 0 {
			exit.Message = fmt.Sprintf("exporting the build cache failed with exit code %d", state.ExitCode)
			logs.add(ctx, exit.Message)
		}
		return exited(exit)
	case strconv.Itoa(state.ExitCode) == builderHostFailed:
		exit.Message = "the builder could not run on its machine"
		failure := failedBuild(c.id, exit.Message, lines)
		failure.FailureTransient = true
		return builderResult{report: failure, exit: exit}
	case state.ExitCode != 0 && registry.endedBuild():
		exit.Message = "the platform's image registry failed during the build; no step of the build did"
		failure := failedBuild(c.id, exit.Message, lines)
		failure.FailureTransient = true
		return builderResult{report: failure, exit: exit}
	case state.ExitCode != 0:
		exit.Message = fmt.Sprintf("the build failed with exit code %d", state.ExitCode)
		return builderResult{report: failedBuild(c.id, exit.Message, lines), exit: exit}
	}
	digest, err := readBuildDigest(metadata)
	if err != nil {
		c.log.Warn("the built image's metadata is unreadable", "error", err)
		exit.Message = "the machine could not read the built image's digest"
		return builderResult{report: failedBuild(c.id, exit.Message, lines), exit: exit}
	}
	logs.add(ctx, "pushed "+build.GetPushRepository()+"@"+digest)
	exit.Message = "build finished"
	return builderResult{report: pushedBuild(c.id, digest), exit: exit}
}

var (
	imageStep   = regexp.MustCompile(`^#(\d+) (?:\[[^\]]*\] )?(?:load metadata for |FROM )(\S+)$`)
	exportStep  = regexp.MustCompile(`^#(\d+) exporting to image$`)
	stepFailure = regexp.MustCompile(`^#(\d+) (?:ERROR|[0-9.]+ error): (.+)$`)
)

const solveFailure = "error: failed to solve: "

// registryFailures reads BuildKit's plain progress for a build that ended
// because its registry did, and not a step or an image of the user's.
// BuildKit fetches layers when a later step needs them, so the step that
// fails is not always the one that fetched; the cause it reports is the same.
// An export also fetches a base layer no step read, from the user's registry.
type registryFailures struct {
	registry string

	mu     sync.Mutex
	steps  map[string]string
	causes []string
	ended  string
}

func (f *registryFailures) read(line string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if m := imageStep.FindStringSubmatch(line); m != nil && strings.HasPrefix(m[2], f.registry) {
		f.steps[m[1]] = ""
	} else if m := exportStep.FindStringSubmatch(line); m != nil {
		f.steps[m[1]] = "://" + f.registry
	} else if m := stepFailure.FindStringSubmatch(line); m != nil {
		if named, tracked := f.steps[m[1]]; tracked && strings.Contains(m[2], named) {
			f.causes = append(f.causes, m[2])
		}
	} else if cause, ok := strings.CutPrefix(line, solveFailure); ok {
		f.ended = cause
	}
}

func (f *registryFailures) endedBuild() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ended != "" && slices.ContainsFunc(f.causes, func(cause string) bool {
		return strings.HasSuffix(f.ended, cause) || strings.HasSuffix(cause, f.ended)
	})
}

func (c *container) buildStartFailure(err error) *hostproto.ContainerExit {
	reason := hostproto.ExitReason_EXIT_REASON_START_FAILED
	if c.isStopping() {
		reason = hostproto.ExitReason_EXIT_REASON_STOPPED
	}
	c.log.Warn("build container did not start", "error", err)
	return &hostproto.ContainerExit{Reason: reason, Message: string(reasonOf(err, "the machine could not start the build"))}
}

func pushedBuild(container, digest string) *hostproto.CompleteImageBuildRequest {
	return &hostproto.CompleteImageBuildRequest{ContainerId: container, Outcome: &hostproto.CompleteImageBuildRequest_Digest{Digest: digest}}
}

func failedBuild(container, message string, tail []string) *hostproto.CompleteImageBuildRequest {
	if len(tail) > 0 {
		message += "\n" + strings.Join(tail, "\n")
	}
	return &hostproto.CompleteImageBuildRequest{ContainerId: container, Outcome: &hostproto.CompleteImageBuildRequest_Failure{Failure: message}}
}

func (c *container) prepareBuildFiles(ctx context.Context, build *hostproto.ImageBuild) error {
	contextDir := filepath.Join(c.dir, "context")
	if src := build.GetContext(); src != nil {
		archive, err := c.a.sources.fetch(ctx, src)
		if err != nil {
			return err
		}
		if err := extractWorkspace(archive, contextDir); err != nil {
			return err
		}
	} else if err := os.MkdirAll(contextDir, 0o755); err != nil {
		return fmt.Errorf("create build context: %w", err)
	}
	dockerfileDir := filepath.Join(c.dir, "dockerfile")
	if err := os.MkdirAll(dockerfileDir, 0o755); err != nil {
		return fmt.Errorf("create dockerfile directory: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dockerfileDir, "Dockerfile"), []byte(build.GetDockerfile()), 0o644); err != nil {
		return fmt.Errorf("write Dockerfile: %w", err)
	}
	for _, dir := range []string{"out", "docker"} {
		path := filepath.Join(c.dir, dir)
		if err := os.MkdirAll(path, 0o700); err != nil {
			return fmt.Errorf("create build directory: %w", err)
		}
		if err := os.Chmod(path, 0o777); err != nil {
			return fmt.Errorf("open build directory: %w", err)
		}
	}
	config, err := dockerConfig(build.GetRegistryAuth())
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(c.dir, "docker", "config.json"), config, 0o644); err != nil {
		return fmt.Errorf("write registry logins: %w", err)
	}
	if len(build.GetSecrets()) == 0 {
		return nil
	}
	secrets := filepath.Join(c.dir, "secrets")
	if err := os.MkdirAll(secrets, 0o700); err != nil {
		return fmt.Errorf("create build secrets directory: %w", err)
	}
	if err := os.Chmod(secrets, 0o755); err != nil {
		return fmt.Errorf("open build secrets directory: %w", err)
	}
	for name, value := range build.GetSecrets() {
		if !envName.MatchString(name) {
			return fmt.Errorf("build secret name %q is invalid", name)
		}
		if err := os.WriteFile(filepath.Join(secrets, name), []byte(value), 0o644); err != nil {
			return fmt.Errorf("write build secret: %w", err)
		}
	}
	return nil
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// buildCDIAnnotation lets BuildKit give the device to a step without a
// device entitlement.
const buildCDIAnnotation = "org.mobyproject.buildkit.device.autoallow"

type buildGPU struct {
	mounts  []mount.Mount
	devices []containertypes.DeviceMapping
}

type cdiEdits struct {
	DeviceNodes []struct {
		Path     string `json:"path"`
		HostPath string `json:"hostPath"`
	} `json:"deviceNodes"`
	Mounts []cdiMount `json:"mounts"`
}

type cdiMount struct {
	HostPath      string   `json:"hostPath"`
	ContainerPath string   `json:"containerPath"`
	Type          string   `json:"type,omitempty"`
	Options       []string `json:"options,omitempty"`
}

func sharedObjectName(path string) string {
	if !strings.Contains(filepath.Base(path), ".so") {
		return ""
	}
	f, err := elf.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	names, err := f.DynString(elf.DT_SONAME)
	if err != nil || len(names) == 0 || strings.Contains(names[0], "/") {
		return ""
	}
	return names[0]
}

// add gives the builder the paths edits name and returns the edits a
// rootless builder can apply. BuildKit applies the spec inside the builder,
// so each path must exist there as on the host. Its hooks are dropped: the
// toolkit's hook binary needs glibc, which the builder lacks. What they do
// that steps need, giving the driver libraries their sonames, is done with
// a second mount of each library under its soname.
func (g *buildGPU) add(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		return raw, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, fmt.Errorf("decode CDI container edits: %w", err)
	}
	delete(fields, "hooks")
	var edits cdiEdits
	if err := json.Unmarshal(raw, &edits); err != nil {
		return nil, fmt.Errorf("decode CDI container edits: %w", err)
	}
	mounts := slices.Clone(edits.Mounts)
	for _, m := range edits.Mounts {
		soname := sharedObjectName(m.HostPath)
		if soname != "" && soname != filepath.Base(m.ContainerPath) {
			mounts = append(mounts, cdiMount{HostPath: m.HostPath, ContainerPath: filepath.Join(filepath.Dir(m.ContainerPath), soname), Options: m.Options})
		}
	}
	if len(mounts) > 0 {
		encoded, err := json.Marshal(mounts)
		if err != nil {
			return nil, fmt.Errorf("encode CDI mounts: %w", err)
		}
		fields["mounts"] = encoded
	}
	bind := func(path string) {
		if path == "" || slices.ContainsFunc(g.mounts, func(m mount.Mount) bool { return m.Source == path }) {
			return
		}
		if _, err := os.Stat(path); err == nil {
			g.mounts = append(g.mounts, mount.Mount{Type: mount.TypeBind, Source: path, Target: path, ReadOnly: true})
		}
	}
	for _, m := range mounts {
		bind(m.HostPath)
	}
	for _, d := range edits.DeviceNodes {
		host := cmp.Or(d.HostPath, d.Path)
		g.devices = append(g.devices, containertypes.DeviceMapping{PathOnHost: host, PathInContainer: d.Path, CgroupPermissions: "rwm"})
	}
	out, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("encode CDI container edits: %w", err)
	}
	return out, nil
}

func writeBuildCDI(ctx context.Context, dir string, gpus []string) (*buildGPU, error) {
	out, err := exec.CommandContext(ctx, "nvidia-ctk", "cdi", "generate", "--format=json", "--device-name-strategy=uuid").Output()
	if err != nil {
		return nil, fmt.Errorf("generate the GPU CDI spec: %w", err)
	}
	type device struct {
		Name           string            `json:"name"`
		Annotations    map[string]string `json:"annotations,omitempty"`
		ContainerEdits json.RawMessage   `json:"containerEdits"`
	}
	var spec struct {
		CDIVersion     string          `json:"cdiVersion"`
		Kind           string          `json:"kind"`
		Devices        []device        `json:"devices"`
		ContainerEdits json.RawMessage `json:"containerEdits,omitempty"`
	}
	if err := json.Unmarshal(out, &spec); err != nil {
		return nil, fmt.Errorf("decode the GPU CDI spec: %w", err)
	}
	gpu := &buildGPU{mounts: []mount.Mount{{Type: mount.TypeBind, Source: dir, Target: buildCDIDir, ReadOnly: true}}}
	if spec.ContainerEdits, err = gpu.add(spec.ContainerEdits); err != nil {
		return nil, err
	}
	held := spec.Devices[:0]
	for _, d := range spec.Devices {
		if slices.Contains(gpus, d.Name) {
			d.Annotations = map[string]string{buildCDIAnnotation: "true"}
			if d.ContainerEdits, err = gpu.add(d.ContainerEdits); err != nil {
				return nil, err
			}
			held = append(held, d)
		}
	}
	if len(held) != len(gpus) {
		return nil, fmt.Errorf("the GPU CDI spec names %d of the build's %d GPUs", len(held), len(gpus))
	}
	spec.Devices = held
	// Device annotations need CDI 0.6.0; the versions are 0.x.0.
	if spec.CDIVersion < "0.6.0" {
		spec.CDIVersion = "0.6.0"
	}
	encoded, err := json.Marshal(spec)
	if err != nil {
		return nil, fmt.Errorf("encode the GPU CDI spec: %w", err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create CDI directory: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "nvidia.json"), encoded, 0o644); err != nil {
		return nil, fmt.Errorf("write the GPU CDI spec: %w", err)
	}
	return gpu, nil
}

func dockerConfig(auths map[string]*hostproto.RegistryAuth) ([]byte, error) {
	type entry struct {
		Auth          string `json:"auth,omitempty"`
		IdentityToken string `json:"identitytoken,omitempty"`
	}
	out := map[string]entry{}
	for host, a := range auths {
		key := host
		if host == "docker.io" {
			key = "https://index.docker.io/v1/"
		}
		e := entry{IdentityToken: a.GetIdentityToken()}
		if a.GetUsername() != "" || a.GetPassword() != "" {
			e.Auth = base64.StdEncoding.EncodeToString([]byte(a.GetUsername() + ":" + a.GetPassword()))
		}
		out[key] = e
	}
	encoded, err := json.Marshal(map[string]any{"auths": out})
	if err != nil {
		return nil, fmt.Errorf("encode registry logins: %w", err)
	}
	return encoded, nil
}

func (a *Agent) createBuilder(ctx context.Context, c *container, image string, spec *hostproto.StartContainer, cache string, gpu *buildGPU) error {
	build := spec.GetBuild()
	insecure := ""
	if build.GetInsecureRegistry() {
		insecure = ",registry.insecure=true"
	}
	args := []string{
		"build", "--frontend", "dockerfile.v0",
		"--local", "context=" + buildContextDir,
		"--local", "dockerfile=" + buildDockerfileDir,
		"--opt", "platform=" + build.GetPlatform(),
	}
	cacheExport := ""
	if ref := build.GetCacheRef(); ref != "" {
		args = append(args, "--import-cache", "type=registry,ref="+ref+insecure)
		cacheExport = "type=registry,ref=" + ref + ",mode=max,compression=" + layerCompression + insecure
	}
	mounts := []mount.Mount{
		{Type: mount.TypeBind, Source: filepath.Join(c.dir, "context"), Target: buildContextDir, ReadOnly: true},
		{Type: mount.TypeBind, Source: filepath.Join(c.dir, "dockerfile"), Target: buildDockerfileDir, ReadOnly: true},
		{Type: mount.TypeBind, Source: filepath.Join(c.dir, "out"), Target: buildOutDir},
		{Type: mount.TypeBind, Source: filepath.Join(c.dir, "docker"), Target: buildDockerConfig, ReadOnly: true},
		{Type: mount.TypeBind, Source: cache, Target: buildCacheDir},
	}
	if a.buildResolvers != "" {
		mounts = append(mounts, mount.Mount{Type: mount.TypeBind, Source: a.buildResolvers, Target: "/etc/resolv.conf", ReadOnly: true})
	}
	if len(build.GetSecrets()) > 0 {
		mounts = append(mounts, mount.Mount{Type: mount.TypeBind, Source: filepath.Join(c.dir, "secrets"), Target: buildSecretsDir, ReadOnly: true})
		for _, name := range slices.Sorted(maps.Keys(build.GetSecrets())) {
			args = append(args, "--secret", "id="+name+",src="+buildSecretsDir+"/"+name)
		}
	}
	env := []string{
		"DOCKER_CONFIG=" + buildDockerConfig,
		"LAZYCLOUD_IMAGE_OUTPUT=type=image,name=" + build.GetPushRepository() + ",push-by-digest=true,push=true,compression=" + layerCompression + insecure,
		"LAZYCLOUD_CACHE_EXPORT=" + cacheExport,
	}
	resources := containerResources(spec.GetResources(), a.capacity, a.topology, int64(pidsLimit), nil)
	if gpu != nil {
		mounts = append(mounts, gpu.mounts...)
		resources.Devices = gpu.devices
		env = append(env, "BUILDKITD_FLAGS=--cdi-spec-dir="+buildCDIDir)
	}
	labels := maps.Clone(a.cfg.Labels)
	if labels == nil {
		labels = map[string]string{}
	}
	labels[labelBuildHost] = a.identity.HostID
	options := client.ContainerCreateOptions{
		Name: c.dockerName(),
		Config: &containertypes.Config{
			Image:      image,
			Entrypoint: []string{"sh", "-c", builderScript, "builder"},
			Cmd:        args,
			Env:        env,
			Labels:     labels,
		},
		HostConfig: &containertypes.HostConfig{
			// Rootless BuildKit creates user namespaces and mounts procfs for
			// each step's sandbox. The builder runs under runc, as gVisor
			// cannot run rootless BuildKit.
			SecurityOpt: []string{"seccomp=unconfined", "apparmor=unconfined"},
			// Empty, not nil: Docker's systempaths=unconfined.
			MaskedPaths:   []string{},
			ReadonlyPaths: []string{},
			NetworkMode:   containertypes.NetworkMode(a.buildNetwork),
			Mounts:        mounts,
			Resources:     resources,
		},
	}
	_, err := a.docker.ContainerCreate(ctx, options)
	if cerrdefs.IsConflict(err) {
		if err := a.removeContainer(ctx, c.dockerName()); err != nil {
			return err
		}
		_, err = a.docker.ContainerCreate(ctx, options)
	}
	if err != nil {
		return fmt.Errorf("create build container: %w", err)
	}
	if _, err := a.docker.ContainerStart(ctx, c.dockerName(), client.ContainerStartOptions{}); err != nil {
		return fmt.Errorf("start build container: %w", err)
	}
	if a.buildNetwork == "host" {
		return nil
	}
	if err := a.isolate(ctx, c); err != nil {
		return errors.Join(err, a.removeContainer(context.WithoutCancel(ctx), c.dockerName()))
	}
	return nil
}

func (a *Agent) followBuildOutput(ctx context.Context, name string, logs buildLogs, watch func(string)) func() []string {
	var mu sync.Mutex
	var tail []string
	done := make(chan struct{})
	a.goOwned(func(context.Context) {
		defer close(done)
		stream, err := a.docker.ContainerLogs(ctx, name, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Follow: true})
		if err != nil {
			logs.add(ctx, fmt.Sprintf("reading build output failed: %v", err))
			return
		}
		defer func() { _ = stream.Close() }()
		reader, writer := io.Pipe()
		a.goOwned(func(context.Context) {
			_, err := stdcopy.StdCopy(writer, writer, stream)
			writer.CloseWithError(err)
		})
		err = readBuildLines(reader, func(line string) {
			mu.Lock()
			tail = append(tail, line)
			if len(tail) > buildTail {
				tail = tail[len(tail)-buildTail:]
			}
			mu.Unlock()
			logs.add(ctx, line)
			watch(line)
		})
		if err != nil && ctx.Err() == nil {
			logs.add(ctx, fmt.Sprintf("reading build output failed: %v", err))
		}
		_ = reader.Close()
	})
	return func() []string {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(tail)
	}
}

const maxBuildLine = 64 << 10

func readBuildLines(r io.Reader, line func(string)) error {
	reader := bufio.NewReaderSize(r, maxBuildLine)
	cut := false
	for {
		chunk, err := reader.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			if !cut {
				line(string(chunk))
			}
			cut = true
			continue
		}
		if len(chunk) > 0 && !cut {
			line(strings.TrimRight(string(chunk), "\r\n"))
		}
		cut = false
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err //nolint:wrapcheck // The caller names the stream.
		}
	}
}

func readBuildDigest(path string) (string, error) {
	data, err := os.ReadFile(path) //nolint:gosec // out/metadata.json in the container's directory, whose id start parsed as a UUID.
	if err != nil {
		return "", fmt.Errorf("read build metadata: %w", err)
	}
	var metadata struct {
		Digest string `json:"containerimage.digest"`
	}
	if err := json.Unmarshal(data, &metadata); err != nil {
		return "", fmt.Errorf("decode build metadata: %w", err)
	}
	if metadata.Digest == "" {
		return "", fmt.Errorf("the build metadata names no image digest")
	}
	return metadata.Digest, nil
}

func (c *container) publishBuild(ctx, work context.Context, layers *layerPublish, request *hostproto.CompleteImageBuildRequest, logs buildLogs) {
	if err := layers.publish(work, request); err != nil {
		reason := err.Error()
		logs.add(ctx, reason)
		request := failedBuild(c.id, reason, nil)
		request.FailureTransient = !errors.Is(err, errLayerContent)
		c.completeBuild(ctx, request)
	}
}

func (c *container) completeBuild(ctx context.Context, request *hostproto.CompleteImageBuildRequest) *hostproto.CompleteImageBuildResponse {
	var resp *hostproto.CompleteImageBuildResponse
	deliverOutcome(ctx, c.a.drain, c.log, "build", publishCallTimeout, func(ctx context.Context) error {
		var err error
		resp, err = c.a.payload.CompleteImageBuild(ctx, request)
		return err
	})
	return resp
}

func (a *Agent) ensureBuildNetwork(ctx context.Context) ([]containerBridge, error) {
	a.buildNetwork = a.cfg.BuildNetwork
	switch a.buildNetwork {
	case dockerBridge:
		return nil, fmt.Errorf("image builds cannot run on the %s network, which is the workloads'", dockerBridge)
	case "host":
		return nil, nil
	case "":
		a.buildNetwork = buildNetworkName
		_, err := a.docker.NetworkCreate(ctx, buildNetworkName, client.NetworkCreateOptions{
			Driver:  "bridge",
			Options: map[string]string{"com.docker.network.bridge.name": buildNetworkName},
		})
		if err != nil && !cerrdefs.IsConflict(err) {
			return nil, fmt.Errorf("create the image build network: %w", err)
		}
	}
	bridge, err := bridgeOf(ctx, a.docker, a.buildNetwork)
	if err != nil {
		return nil, err
	}
	a.buildResolvers = hostResolvers()
	return []containerBridge{bridge}, nil
}

// hostResolvers is the host's file of the resolvers it asks itself, which
// builds on a bridge network read in place of Docker's. On a network of
// its own Docker hands a container its embedded resolver on loopback;
// BuildKit keeps a loopback resolver from build steps and gives them
// public ones, so steps would stop resolving what the host resolves. Empty
// when the host lists none that a container can reach.
func hostResolvers() string {
	for _, path := range []string{"/etc/resolv.conf", "/run/systemd/resolve/resolv.conf"} {
		data, err := os.ReadFile(path) //nolint:gosec // fixed paths
		if err != nil {
			continue
		}
		for line := range strings.Lines(string(data)) {
			fields := strings.Fields(line)
			if len(fields) < 2 || fields[0] != "nameserver" {
				continue
			}
			if resolver, err := netip.ParseAddr(fields[1]); err == nil && !resolver.IsLoopback() {
				return path
			}
		}
	}
	return ""
}

func (a *Agent) removeBuildContainers(ctx context.Context) error {
	return a.removeLabeled(ctx, labelBuildHost)
}

func (a *Agent) removeHostContainers(ctx context.Context) error {
	if err := a.removeLabeled(ctx, labelHost); err != nil {
		return err
	}
	if err := a.volumes.removeAll(ctx); err != nil {
		return err
	}
	return a.removeBuildContainers(ctx)
}

func (a *Agent) removeLabeled(ctx context.Context, label string) error {
	list, err := a.docker.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: client.Filters{}.Add("label", label+"="+a.identity.HostID),
	})
	if err != nil {
		return fmt.Errorf("list containers: %w", err)
	}
	for _, summary := range list.Items {
		if err := a.removeContainer(ctx, summary.ID); err != nil {
			return err
		}
	}
	return nil
}
