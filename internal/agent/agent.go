// Package agent connects a host to the control plane and runs the containers
// the server assigns to it. It reports observed container state over the host
// session and moves task inputs, results and logs on separate calls. It has
// no database access; the server's durable state is the authority.
package agent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/feature/ec2/imds"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/google/uuid"
	"github.com/moby/moby/client"
	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/AmbientWare/lazycloud/internal/cpu"
	"github.com/AmbientWare/lazycloud/internal/diskengine"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/imagefs/layersource"
	"github.com/AmbientWare/lazycloud/internal/platformimages"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

const (
	containerRuntimeDir     = "/opt/lazycloud/runtime"
	containerSupervisor     = "/opt/lazycloud/bin/supervisor"
	containerWorkspace      = "/workspace"
	containerLinkDir        = "/run/lazycloud"
	containerVolumeCache    = "/opt/lazycloud/volume-cache"
	containerVolumeCacheLib = "/opt/lazycloud/lib/volume-cache.so"
	linkSocketName          = "agent.sock"
	httpSocketName          = "http.sock"
	containerAPIDir         = "/run/lazycloud-api"
	containerAPISocket      = containerAPIDir + "/api.sock"
)

const maxIdleRequestConns = 64

// maxSocketPath is the longest Unix socket path Linux accepts.
const maxSocketPath = 107

const maxMessageBytes = 512 << 20

const dockerWait = 30 * time.Second

// StopTimeout is how long the agent has to exit once told to stop: its
// service unit kills it after that. Outcome calls in flight at the stop get
// drainTimeout of it, which leaves the rest for shutdown and telemetry.
const (
	StopTimeout  = 30 * time.Second
	drainTimeout = StopTimeout - 10*time.Second
)

const exitRetention = 10 * time.Minute

// Config configures an agent.
type Config struct {
	// Server is the control plane's gRPC address, host:port. The agent dials
	// it with TLS and verifies the server's certificate against the system
	// roots and ServerCA, a PEM bundle, when set. ServerPlaintext dials
	// without TLS and is accepted only for a loopback server.
	Server          string
	ServerCA        string
	ServerPlaintext bool
	// StateDir holds the host identity, the source and build caches and
	// per-container workspaces and sockets.
	StateDir string
	// SocketDir holds one directory per container with its link socket. Unix
	// socket paths are limited to 107 bytes, so it must be short.
	SocketDir string
	// JoinToken enrolls the host on first start. JoinTokenFile holds it
	// instead and is deleted once the host is enrolled.
	JoinToken     string
	JoinTokenFile string
	// CloudHostID enrolls a cloud instance with its instance-profile identity
	// in place of a join token.
	CloudHostID string
	// IMDSEndpoint is the instance metadata service. Set, the agent reports
	// Spot interruption notices, asking for one every InterruptionPoll.
	IMDSEndpoint     string
	InterruptionPoll time.Duration
	// Hostname is reported at enrollment; empty uses the system's.
	Hostname string
	// RuntimeDir holds managed Python runtimes at <dir>/<python_version>.
	RuntimeDir string
	// SupervisorPath is the static supervisor binary mounted into containers.
	SupervisorPath string
	// OCIRuntime is the Docker runtime name, runc locally and runsc in
	// production.
	OCIRuntime   string
	DatabaseHost bool
	// AllowPrivilegedDocker lets docker_enabled containers run privileged
	// under a runtime other than runsc. They hold the host kernel's full
	// privilege there, so no tenant rule holds for them: they can remove
	// their network filter and their limits. Only hosts serving trusted
	// tenants set it.
	AllowPrivilegedDocker bool
	// GeeseFSPath is the pinned GeeseFS binary that mounts workspace volume
	// buckets; empty means the host mounts no volumes.
	GeeseFSPath string
	// TrustBundle is the CA bundle GeeseFS verifies object stores against;
	// required with GeeseFSPath.
	TrustBundle string
	// VolumeCacheLib is the preload library workloads with platform volumes
	// get, which opens cached objects in place of the mount's files; empty
	// gives none.
	VolumeCacheLib string
	// BuildNetwork is the Docker network image builds run on; empty is a
	// bridge network the agent creates for them. It must reach the platform
	// registry and the base images' registries, and it is never the
	// workloads' network: a build step would take an address there that
	// the agent knows no container by.
	BuildNetwork string
	// Limits caps the offered capacity.
	Limits Limits
	// Labels are added to every container the agent creates.
	Labels map[string]string
	// AgentRoot is the install root the service wrapper runs releases from;
	// with Executable inside its releases the agent can update itself.
	AgentRoot  string
	Executable string
	Version    string
	Logger     *slog.Logger
	// Telemetry traces calls to the server and attempts; nil traces
	// nothing.
	Telemetry *telemetry.Telemetry
	// TraceSocket is where the agent receives OTLP spans from its own
	// tracer and the snapshotter and sends them to the server; empty serves
	// none.
	TraceSocket string
	// MetricsInterval paces container metric samples; zero means 5 s.
	MetricsInterval time.Duration
	// CommitAfter is how long a session must stay open before a release on
	// trial counts as working and is committed; DefaultCommitAfter in
	// production.
	CommitAfter  time.Duration
	clock        sleepClock
	blockDevices string
	// storageResolver finds the platform's storage by name; nil is the
	// machine's own resolver.
	storageResolver *net.Resolver
}

// Agent owns one host's connection and containers.
type Agent struct {
	cfg             Config
	log             *slog.Logger
	docker          *client.Client
	dockerRefusal   string
	checkpoints     bool
	identity        identity
	capacity        *hostproto.Capacity
	topology        cpu.Topology
	bootID          string
	sources         *sourceCache
	images          *imageCache
	peerAddress     string
	pods            *podEndpoint
	buildNetwork    string
	buildResolvers  string
	platform        *platformImages
	volumes         *volumes
	layers          *layerSources
	buildCaches     *buildCaches
	diskQuota       bool
	diskEngine      *diskengine.Engine
	diskErr         error
	diskLocks       diskLocks
	releaseNow      chan struct{}
	netfilters      chan struct{}
	snapshots       chan struct{}
	publishes       chan struct{}
	payload         hostproto.HostServiceClient
	control         hostproto.HostServiceClient
	serverConns     []*grpc.ClientConn
	conns           *connTracker
	http            *http.Client
	gpus            gpuPool
	metadata        *imds.Client
	data            *dataLink
	updatable       bool
	committed       chan struct{}
	clock           sleepClock
	reconnectNow    chan struct{}
	interruptionNow chan struct{}
	reclaiming      chan struct{}
	reclaimed       sync.Once
	reserveSlot     chan struct{}

	work    sync.WaitGroup
	ctx     context.Context
	drain   context.Context
	restart func(error)

	metrics agentMetrics

	mu             sync.Mutex
	containers     map[string]*container
	session        *sessionOut
	operations     map[string]struct{}
	interruption   *interruption
	trial          string
	updating       bool
	readyReserve   sleepAttempt
	reserveRequest string
}

// Run enrolls if needed, adopts containers left by a previous agent and
// keeps a session open until ctx ends. Containers keep running when the
// agent stops; the next agent adopts them.
func Run(ctx context.Context, cfg Config) error {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.DatabaseHost {
		cfg.OCIRuntime = runtimeRunc
	}
	for _, dir := range []string{cfg.StateDir, filepath.Join(cfg.StateDir, "containers"), filepath.Join(cfg.StateDir, "sources")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create state directory: %w", err)
		}
	}
	if n := len(filepath.Join(cfg.SocketDir, "01234567-89ab-cdef-0123-456789abcdef", linkSocketName)); n > maxSocketPath {
		return fmt.Errorf("socket directory %q gives %d-byte socket paths; the limit is %d", cfg.SocketDir, n, maxSocketPath)
	}
	if err := os.MkdirAll(cfg.SocketDir, 0o700); err != nil {
		return fmt.Errorf("create socket directory: %w", err)
	}
	if cfg.IMDSEndpoint != "" && cfg.InterruptionPoll <= 0 {
		return errors.New("an agent that reads IMDS needs a positive interruption poll")
	}
	if cfg.CommitAfter <= 0 {
		return fmt.Errorf("the update commit delay must be positive, not %s", cfg.CommitAfter)
	}
	if _, err := os.Stat(cfg.SupervisorPath); err != nil {
		return fmt.Errorf("supervisor binary: %w", err)
	}
	if cfg.GeeseFSPath != "" {
		if cfg.TrustBundle == "" {
			return errors.New("volume mounts need a CA bundle: set --trust-bundle or SSL_CERT_FILE")
		}
		if _, err := os.Stat(cfg.TrustBundle); err != nil {
			return fmt.Errorf("CA bundle: %w", err)
		}
	}
	docker, err := client.New(client.FromEnv)
	if err != nil {
		return fmt.Errorf("create docker client: %w", err)
	}
	defer func() { _ = docker.Close() }()
	ctrd, err := containerd.New(layersource.ContainerdSocket, containerd.WithDefaultNamespace(layersource.DockerNamespace))
	if err != nil {
		return fmt.Errorf("create containerd client: %w", err)
	}
	defer func() { _ = ctrd.Close() }()
	clock := cfg.clock
	if clock == nil {
		if clock, err = openKernelClock(); err != nil {
			return err
		}
	}
	defer func() { _ = clock.close() }()

	machine, err := detect(ctx)
	if err != nil {
		return err
	}
	offered := resolveOffer(machine, cfg.Limits)
	diskErr := diskengine.Check()
	offered.capacity.DiskSlots = diskSlots(diskErr)
	if err := isolateSandboxRuntime(ctx, docker, cfg.OCIRuntime); err != nil {
		cfg.Logger.Warn("the sandbox runtime's binary has no mount of its own; a detached disk's device stays taken until the sandboxes started beside it exit", "error", err)
	}
	dockerRefusal, dockerEnabled := dockerEnabledCheck(ctx, docker, cfg)
	offered.checks = append([]*hostproto.PreflightCheck{
		dockerCheck(ctx, docker), snapshotterCheck(ctx, docker, cfg.DatabaseHost), bridgeTableCheck(ctx, docker), dockerEnabled,
	}, offered.checks...)
	if cfg.DatabaseHost {
		offered.checks = append(offered.checks, remapCheck(ctx, docker))
	} else {
		offered.checks = append(offered.checks, runtimeCheck(cfg.RuntimeDir, machine.architecture))
	}
	var metadata *imds.Client
	if cfg.IMDSEndpoint != "" {
		metadata = newIMDS(cfg.IMDSEndpoint)
	}
	id, err := loadOrEnroll(ctx, cfg, offered, metadata)
	if err != nil {
		return err
	}
	if failed := offered.failed(); len(failed) > 0 {
		return fmt.Errorf("preflight: %s", describeChecks(failed))
	}
	cfg.Logger = cfg.Logger.With("host_id", id.HostID)
	attempt, err := loadSleepAttempt(cfg.StateDir)
	if err != nil {
		return err
	}

	conns := newConnTracker()
	control, err := dialServer(cfg, id.HostToken, grpc.WithContextDialer(conns.dial))
	if err != nil {
		return err
	}
	defer func() { _ = control.Close() }()
	payload, err := dialServer(cfg, id.HostToken, grpc.WithContextDialer(conns.dial))
	if err != nil {
		return err
	}
	defer func() { _ = payload.Close() }()
	traffic, err := dialServer(cfg, id.HostToken, grpc.WithContextDialer(conns.dial))
	if err != nil {
		return err
	}
	defer func() { _ = traffic.Close() }()

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	drain, endDrain := context.WithCancel(context.WithoutCancel(ctx))
	defer endDrain()
	drainAfterStop := context.AfterFunc(ctx, func() { time.AfterFunc(drainTimeout, endDrain) })
	defer drainAfterStop()
	httpClient := &http.Client{}
	route, err := routeHost(ctx, cfg)
	if err != nil {
		cfg.Logger.Warn("the host's own address is unknown; other hosts reach neither its volume cache nor its pods directly", "error", err)
	}
	a := &Agent{
		cfg:             cfg,
		log:             cfg.Logger,
		peerAddress:     peerAddress(cfg, route),
		docker:          docker,
		dockerRefusal:   dockerRefusal,
		checkpoints:     canCheckpoint(ctx, docker, cfg.OCIRuntime),
		identity:        id,
		capacity:        offered.capacity,
		topology:        machine.topology,
		gpus:            gpuPool{offered: offered.gpus},
		bootID:          bootID(),
		sources:         &sourceCache{dir: filepath.Join(cfg.StateDir, "sources"), http: httpClient},
		buildCaches:     newBuildCaches(filepath.Join(cfg.StateDir, "build-cache"), buildCacheBytes, cfg.Logger.With("component", "build-cache")),
		images:          newImageCache(ctrd, docker, cfg.DatabaseHost),
		platform:        newPlatformImages(platformimages.Agent(cfg.DatabaseHost)...),
		payload:         hostproto.NewHostServiceClient(payload),
		control:         hostproto.NewHostServiceClient(control),
		serverConns:     []*grpc.ClientConn{control, payload, traffic},
		conns:           conns,
		http:            httpClient,
		metadata:        metadata,
		updatable:       updatable(cfg.AgentRoot, cfg.Executable),
		committed:       make(chan struct{}),
		clock:           clock,
		reconnectNow:    make(chan struct{}, 1),
		interruptionNow: make(chan struct{}, 1),
		reclaiming:      make(chan struct{}),
		reserveSlot:     make(chan struct{}, 1),
		readyReserve:    attempt,
		ctx:             ctx,
		drain:           drain,
		restart:         cancel,
		containers:      make(map[string]*container),
		releaseNow:      make(chan struct{}, 1),
		netfilters:      make(chan struct{}, maxNetfilterRuns),
		snapshots:       make(chan struct{}, maxSnapshots),
		publishes:       make(chan struct{}, maxPublishes),
		operations:      make(map[string]struct{}),
	}
	if a.pods, err = newPodEndpoint(a, hostproto.NewHostDataClient(traffic)); err != nil {
		return err
	}
	a.volumes = newVolumes(a)
	defer a.volumes.close()
	snapshotter, err := layersource.Dial(layersource.Socket)
	if err != nil {
		return err
	}
	defer func() { _ = snapshotter.Close() }()
	a.layers = newLayerSources(snapshotter)
	a.volumes.sources = snapshotter.Volumes
	a.diskEngine = diskengine.New(layersource.DiskRoot, snapshotter.Disks, a.log.With("component", "disk"))
	if a.diskErr = diskErr; a.diskErr != nil {
		a.log.Info("durable disks are unavailable on this host", "reason", a.diskErr)
	}
	if a.diskQuota, err = detectDiskQuota(ctx, docker); err != nil {
		return err
	}
	if !a.diskQuota {
		a.log.Warn("docker storage here cannot limit container disk; disk limits are not enforced")
	}
	var registerer prometheus.Registerer
	if cfg.Telemetry != nil {
		registerer = cfg.Telemetry.Registry
	}
	a.metrics = newAgentMetrics(a, registerer)
	defer func() {
		cancel(nil)
		a.shutdown()
	}()
	if err := a.removeBuildContainers(ctx); err != nil {
		return err
	}
	builds, err := a.ensureBuildNetwork(ctx)
	if err != nil {
		return err
	}
	if err := a.pods.open(ctx, builds, route, cfg.CloudHostID != ""); err != nil {
		return fmt.Errorf("take the containers' pod connections: %w", err)
	}
	a.goOwned(a.pods.reconcile)
	a.goOwned(a.pods.keepUsed)
	adopted, err := a.adopt(ctx)
	if err != nil {
		return err
	}
	if err := a.replaceSnapshotter(ctx); err != nil {
		a.log.Warn("replacing the snapshotter failed", "error", err)
	}
	a.volumes.adoptGrants()
	a.recoverDisks(ctx)
	a.log.Info("agent started", "containers", len(a.containers), "cpu_millis", a.capacity.GetCpuMillis(),
		"memory_bytes", a.capacity.GetMemoryBytes(), "gpus", a.capacity.GetGpuCount(), "updatable", a.updatable)
	if a.updatable && readMarker(cfg.StateDir, TrialFile) == cfg.Version {
		a.trial = cfg.Version
		a.goOwned(a.watchTrial)
	}
	a.goOwned(a.watchSleep)
	if metadata != nil {
		a.goOwned(a.watchInterruptions)
	}
	a.goOwned(a.pruneExited)
	a.goOwned(func(ctx context.Context) { a.layers.refreshLoop(ctx, a.log) })
	a.data = &dataLink{a: a, client: a.pods.client, quiet: make(chan struct{}, 1)}
	a.goOwned(func(ctx context.Context) {
		awaitRelinked(ctx, adopted)
		a.data.run(ctx)
	})
	a.goOwned(a.sampleUsage)
	a.goOwned(a.releaseLoop)
	if cfg.TraceSocket != "" {
		a.goOwned(a.serveTraces)
	}
	err = a.sessions(ctx)
	if errors.Is(err, ErrCredentialRevoked) {
		cleanup, done := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer done()
		if rmErr := a.removeHostContainers(cleanup); rmErr != nil {
			a.log.Error("remove containers of a revoked host", "error", rmErr)
		}
		a.pods.removed.Store(true)
	}
	if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
		return fmt.Errorf("agent stopped: %w", cause)
	}
	return err
}

func describeChecks(checks []*hostproto.PreflightCheck) string {
	messages := make([]string, 0, len(checks))
	for _, check := range checks {
		messages = append(messages, check.GetName()+": "+check.GetMessage())
	}
	return strings.Join(messages, "; ")
}

func dockerCheck(ctx context.Context, docker *client.Client) *hostproto.PreflightCheck {
	deadline := time.Now().Add(dockerWait)
	for {
		pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, err := docker.Ping(pingCtx, client.PingOptions{})
		cancel()
		if err == nil {
			return check("docker", true, "Docker is reachable", "")
		}
		if time.Now().After(deadline) || !hostproto.Sleep(ctx, time.Second) {
			return check("docker", false, "Docker is not reachable: "+err.Error(),
				"start Docker and check that docker info works")
		}
	}
}

func dockerEnabledCheck(ctx context.Context, docker *client.Client, cfg Config) (string, *hostproto.PreflightCheck) {
	var refusal string
	if info, err := docker.Info(ctx, client.InfoOptions{}); err != nil {
		refusal = "Docker's runtimes are unknown: " + err.Error()
	} else {
		refusal = dockerRefusal(cfg.OCIRuntime, cfg.AllowPrivilegedDocker, slices.Collect(maps.Keys(info.Info.Runtimes)))
	}
	if refusal != "" {
		return refusal, &hostproto.PreflightCheck{Name: "docker-enabled", Message: refusal, Severity: severityWarning}
	}
	return "", check("docker-enabled", true, "docker_enabled containers run here", "")
}

func snapshotterCheck(ctx context.Context, docker *client.Client, databaseHost bool) *hostproto.PreflightCheck {
	const socket = layersource.Socket
	const remediation = "run lazycloud-agent install-service as root, which installs lazycloud-snapshotter and sets Docker's storage driver"
	if info, err := os.Stat(socket); err != nil || info.Mode()&os.ModeSocket == 0 {
		return check("snapshotter", false, "lazycloud-snapshotter is not serving "+socket, remediation)
	}
	if databaseHost {
		return check("snapshotter", true, "lazycloud-snapshotter serves volumes and disks; Docker stores images itself", "")
	}
	info, err := docker.Info(ctx, client.InfoOptions{})
	if err != nil {
		return check("snapshotter", false, "Docker's storage driver is unknown: "+err.Error(), remediation)
	}
	if driver := info.Info.Driver; driver != layersource.Snapshotter {
		return check("snapshotter", false, fmt.Sprintf("Docker's storage driver is %q, not %q", driver, layersource.Snapshotter), remediation)
	}
	return check("snapshotter", true, "Docker stores images on lazycloud-snapshotter", "")
}

// bridgeTableCheck finds out before the host is offered work whether the
// kernel takes the tables that keep containers from the host.
func bridgeTableCheck(ctx context.Context, docker *client.Client) *hostproto.PreflightCheck {
	const name = "container-network"
	bridge, err := bridgeOf(ctx, docker, dockerBridge)
	if err != nil {
		return check(name, false, err.Error(), "give Docker's default bridge network an IPv4 subnet")
	}
	if err := probeBridgeFilter("lazycloud-probe-"+uuid.NewString()[:8], bridge); err != nil {
		return check(name, false, "the kernel refuses the rules that keep containers from this machine's ports: "+err.Error(),
			"run as root on a kernel that loads nf_tables with nft_ct, nft_reject_ipv4, nft_reject_ipv6, nft_redir and nft_chain_nat")
	}
	return check(name, true, "containers are kept from this machine's ports", "")
}

func remapCheck(ctx context.Context, docker *client.Client) *hostproto.PreflightCheck {
	const remediation = "run lazycloud-agent install-service --database-host as root, which sets Docker's user namespace remapping and storage driver"
	info, err := docker.Info(ctx, client.InfoOptions{})
	if err != nil {
		return check("userns-remap", false, "Docker's user namespace remapping is unknown: "+err.Error(), remediation)
	}
	if info.Info.Driver != "overlay2" {
		return check("userns-remap", false, fmt.Sprintf("Docker's storage driver is %q, not overlay2", info.Info.Driver), remediation)
	}
	root := fmt.Sprintf("%d.%d", hostproto.DatabaseRemapRoot, hostproto.DatabaseRemapRoot)
	if !slices.Contains(info.Info.SecurityOptions, "name=userns") || filepath.Base(info.Info.DockerRootDir) != root {
		return check("userns-remap", false, fmt.Sprintf("Docker does not map container root to host id %d", hostproto.DatabaseRemapRoot), remediation)
	}
	return check("userns-remap", true, fmt.Sprintf("Docker maps container root to host id %d", hostproto.DatabaseRemapRoot), "")
}

func (a *Agent) tracer() trace.Tracer {
	if a.cfg.Telemetry == nil {
		return noop.NewTracerProvider().Tracer("")
	}
	return a.cfg.Telemetry.Tracer()
}

func (a *Agent) goOwned(fn func(context.Context)) {
	a.work.Go(func() { fn(a.ctx) })
}

func (a *Agent) shutdown() {
	for _, c := range a.trackedContainers() {
		c.detach()
	}
	a.work.Wait()
}

func (a *Agent) trackedContainers() []*container {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Collect(maps.Values(a.containers))
}

func (a *Agent) track(c *container) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.containers[c.id] = c
}

func (a *Agent) lookup(id string) *container {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.containers[id]
}

func (a *Agent) pruneExited(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		a.mu.Lock()
		for id, c := range a.containers {
			if c.expired(time.Now()) {
				delete(a.containers, id)
			}
		}
		a.mu.Unlock()
	}
}

type hostToken string

func (t hostToken) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{"authorization": "Bearer " + string(t)}, nil
}

func (hostToken) RequireTransportSecurity() bool { return false }

// ErrPlaintextRemote refuses a plaintext connection to a server that is not
// on this host: host tokens and workload data would cross the network in
// the clear.
var ErrPlaintextRemote = errors.New("plaintext is only allowed to a loopback server; use TLS")

func serverTransport(cfg Config) (credentials.TransportCredentials, error) {
	if cfg.ServerPlaintext {
		if !hostproto.LoopbackAddress(cfg.Server) {
			return nil, fmt.Errorf("server %s: %w", cfg.Server, ErrPlaintextRemote)
		}
		return insecure.NewCredentials(), nil
	}
	roots, err := x509.SystemCertPool()
	if err != nil {
		roots = x509.NewCertPool()
	}
	if cfg.ServerCA != "" {
		pem, err := os.ReadFile(cfg.ServerCA)
		if err != nil {
			return nil, fmt.Errorf("read server CA bundle: %w", err)
		}
		if !roots.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("server CA bundle %s holds no certificate", cfg.ServerCA)
		}
	}
	return credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}), nil
}

func dialServer(cfg Config, token string, extra ...grpc.DialOption) (*grpc.ClientConn, error) {
	transport, err := serverTransport(cfg)
	if err != nil {
		return nil, err
	}
	address := cfg.Server
	options := []grpc.DialOption{
		grpc.WithTransportCredentials(transport),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(maxMessageBytes), grpc.MaxCallSendMsgSize(maxMessageBytes)),
	}
	if t := cfg.Telemetry; t != nil {
		options = append(options, t.GRPCDialOption())
	}
	if token != "" {
		options = append(options, grpc.WithPerRPCCredentials(hostToken(token)))
	}
	options = append(options, extra...)
	conn, err := grpc.NewClient(address, options...)
	if err != nil {
		return nil, fmt.Errorf("dial server %s: %w", address, err)
	}
	return conn, nil
}

func bootID() string {
	id, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return string(trimNewline(id))
}

func trimNewline(b []byte) []byte {
	for len(b) > 0 && (b[len(b)-1] == '\n' || b[len(b)-1] == '\r') {
		b = b[:len(b)-1]
	}
	return b
}

// Errors that end Run for good: restarting the agent cannot fix them, so its
// service does not restart it.
var (
	// ErrCredentialRevoked: the server refused the host token, as after the
	// machine was removed. The identity is deleted so a new join can enroll.
	ErrCredentialRevoked = errors.New("host credential revoked")
	// ErrEnrollmentRefused: the server refused the join token or identity.
	ErrEnrollmentRefused = errors.New("enrollment refused")
	// ErrPreflightFailed: an error-severity preflight check failed.
	ErrPreflightFailed = errors.New("preflight failed")
)

func peerAddress(cfg Config, route string) string {
	if cfg.GeeseFSPath == "" || route == "" || cfg.DatabaseHost {
		return ""
	}
	return net.JoinHostPort(route, strconv.Itoa(hostproto.VolumePeerPort))
}

func routeHost(ctx context.Context, cfg Config) (string, error) {
	server := cfg.Server
	if _, _, err := net.SplitHostPort(server); err != nil {
		server = net.JoinHostPort(server, "443")
	}
	source, err := hostproto.RouteSource(ctx, "udp", server)
	if err != nil {
		return "", err
	}
	return source.String(), nil
}
