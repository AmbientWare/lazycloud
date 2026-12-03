//go:build hostruntime

// Package acceptance runs cross-owner workflows against real PostgreSQL, the
// local object store, a registry, Docker with lazycloud-snapshotter and the
// managed Python runtime: server owners, scheduler loops and an agent in one
// test process. The managed image and the agent's platform images convert
// for real, so the first start of a test waits for those conversions.
// Each test runs its own platform over its own database, in parallel with
// the others unless it needs the host to itself. The hostruntime build tag
// keeps the package out of the default go test run;
// deploy/local/acceptance.sh runs it on a host.
package acceptance

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moby/moby/client"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"

	"github.com/AmbientWare/lazycloud/acceptance/convert"
	"github.com/AmbientWare/lazycloud/internal/agent"
	"github.com/AmbientWare/lazycloud/internal/api"
	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/callbacks"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/control"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/edge"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/hostsession"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/imagefs/imagefstest"
	"github.com/AmbientWare/lazycloud/internal/images"
	"github.com/AmbientWare/lazycloud/internal/schedules"
	"github.com/AmbientWare/lazycloud/internal/scheduling"
	"github.com/AmbientWare/lazycloud/internal/secrets"
	"github.com/AmbientWare/lazycloud/internal/secrets/secretstest"
	"github.com/AmbientWare/lazycloud/internal/storage"
	"github.com/AmbientWare/lazycloud/internal/storage/storagetest"
	"github.com/AmbientWare/lazycloud/internal/supervisor/supervisortest"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

const (
	pythonVersion = "3.12"
	testLabel     = "lazycloud.acceptance"
)

var supervisorBinary, registry string //nolint:gochecknoglobals // Set once in TestMain.

var objectStore storage.Config //nolint:gochecknoglobals // Set once in TestMain.

var tlsStore storagetest.HTTPS //nolint:gochecknoglobals // Set once in TestMain.

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "lcaccept")
	if err != nil {
		panic(err)
	}
	if supervisorBinary, err = supervisortest.Build(context.Background(), dir); err != nil {
		panic(err)
	}
	address, stop, err := imagefstest.StartRegistry(context.Background())
	if err != nil {
		panic(err)
	}
	registry = address
	if err := pushPythonBase(); err != nil {
		stop()
		panic(err)
	}
	store, removeStore, err := storagetest.Open(context.Background())
	if err != nil {
		stop()
		panic(err)
	}
	objectStore = store
	if tlsStore, err = storagetest.OpenTLS(context.Background(), dir); err != nil {
		stop()
		_ = removeStore(context.Background())
		panic(err)
	}
	code := m.Run()
	if err := removeRegistryImages(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = max(code, 1)
	}
	if err := removeStore(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, "remove the test buckets:", err)
		code = max(code, 1)
	}
	stop()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func removeRegistryImages() error {
	out, err := exec.CommandContext(context.Background(), "docker", "image", "ls", "--no-trunc", "--format", "{{.Repository}} {{.ID}}").Output()
	if err != nil {
		return fmt.Errorf("list images: %w", err)
	}
	removed := map[string]bool{}
	for line := range strings.Lines(string(out)) {
		repository, id, _ := strings.Cut(strings.TrimSpace(line), " ")
		if !strings.HasPrefix(repository, registry+"/") || removed[id] {
			continue
		}
		removed[id] = true
		if out, err := exec.CommandContext(context.Background(), "docker", "image", "rm", "-f", id).CombinedOutput(); err != nil {
			return fmt.Errorf("remove %s: %w: %s", repository, err, out)
		}
		if exec.CommandContext(context.Background(), "docker", "image", "inspect", id).Run() == nil {
			return fmt.Errorf("remove %s: it remains", repository)
		}
	}
	return nil
}

type platform struct {
	t         *testing.T
	pool      *pgxpool.Pool
	control   *control.Control
	storage   *storage.Storage
	execution *execution.Execution
	edge      *edge.Edge
	secrets   *secrets.Secrets
	workspace identity.Workspace
	token     string
	edgeAddr  string
	client    *http.Client
	socketDir string
	api       string
	geesefs   string
	newEdge   func(url, relay string) (*edge.Edge, error)
	compute   *compute.Compute
	images    *images.Images
	hosts     string
	join      string
	dirs      string
	// agents counts the agents runAgent started: a Prometheus registry
	// refuses a second agent's metrics.
	agents int
	ctx    context.Context //nolint:containedctx // The platform's lifetime.
	wg     *sync.WaitGroup
	logger *slog.Logger
	tel    *telemetry.Telemetry
}

type serverOptions struct {
	dist string
}

func (p *platform) port() string {
	_, port, _ := net.SplitHostPort(p.edgeAddr)
	return port
}

func listenLoopback(t *testing.T) net.Listener {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func runtimeDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.Abs("../.lazycloud/runtime")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, pythonVersion, "uvicorn")); err != nil {
		t.Skipf("the managed runtime is missing; run deploy/local/build-runtime.sh .lazycloud/runtime %s: %v", pythonVersion, err)
	}
	return dir
}

func pushPythonBase() error {
	target := "python-" + strings.ReplaceAll(pythonVersion, ".", "")
	bake := exec.CommandContext(context.Background(), "docker", "buildx", "bake", "--progress", "quiet",
		"-f", "deploy/images/docker-bake.hcl", target, "--push")
	bake.Dir = ".."
	bake.Env = append(os.Environ(), "REGISTRY="+registry+"/release", "VERSION=acceptance")
	bake.Stdout, bake.Stderr = os.Stdout, os.Stderr
	if err := bake.Run(); err != nil {
		return fmt.Errorf("build the Python base: %w", err)
	}
	// A Docker Engine builder also keeps the image; the tests read the
	// registry's.
	_ = exec.CommandContext(context.Background(), "docker", "image", "rm", "-f", registry+"/release/python:"+pythonVersion+"-acceptance").Run()
	return nil
}

func imagesConfig() images.Config {
	return images.Config{
		Registry: registry, Repository: "lazycloud", Insecure: true, ManagedBase: registry + "/release/python:{version}-acceptance",
		BuildCPU: 500, PlatformTransferBackoff: images.PlatformTransferBackoff,
	}
}

// convertImages runs ./convert/cmd outside this binary's race
// instrumentation, which makes conversion many times slower.
func convertImages(ctx context.Context, pool *pgxpool.Pool) error {
	started := time.Now()
	spec, err := json.Marshal(convert.Spec{Database: pool.Config().ConnString(), Store: objectStore, Images: imagesConfig(), Python: pythonVersion}) //nolint:staticcheck // imagesConfig leaves ECR nil, the one field JSON cannot hold.
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "go", "run", "./convert/cmd")
	cmd.Stdin = bytes.NewReader(spec)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("convert the platform and managed images: %w", err)
	}
	fmt.Printf("converted the platform and managed images once in %s\n", time.Since(started).Round(time.Millisecond))
	return nil
}

func startPlatform(t *testing.T) *platform {
	t.Helper()
	p := startServer(t, serverOptions{})
	p.runAgent()
	p.awaitHost()
	return p
}

func startServer(t *testing.T, opts serverOptions) *platform {
	t.Helper()
	runtimeDir(t)
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	tel, err := telemetry.StartFromEnv(ctx, "acceptance", "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tel.Shutdown(context.Background()) })
	pool := dbtest.NewPrepared(t, "converted images", convertImages)
	p := &platform{
		t: t, pool: pool, control: control.NewControl(pool), storage: storage.NewStorage(pool, objectStore, compute.NewCompute(pool, nil, compute.Config{})),
		execution: execution.NewExecution(pool), ctx: ctx, wg: &wg, logger: logger, tel: tel,
	}
	ident := identity.NewIdentity(pool, identity.Config{PublicURL: "http://127.0.0.1"})
	if _, err := ident.CreateUser(ctx, "dev@lazycloud.test", false); err != nil {
		t.Fatal(err)
	}
	ws, err := ident.CreateWorkspace(ctx, "ws", "dev@lazycloud.test")
	if err != nil {
		t.Fatal(err)
	}
	p.workspace = ws
	if p.token, err = ident.CreateToken(ctx, "dev@lazycloud.test", "", "test"); err != nil {
		t.Fatal(err)
	}

	listener := database.NewListener(pool, logger, append(api.Channels(), database.ChannelHost, database.ChannelExecution)...)
	edgeListener, relayListener := listenLoopback(t), listenLoopback(t)
	p.edgeAddr = edgeListener.Addr().String()
	p.newEdge = func(url, relay string) (*edge.Edge, error) {
		return edge.NewEdge(pool, ident, p.execution, listener, edge.Config{URL: url, RelayAddress: relay, SessionPool: pool, FailureCheckInterval: edge.FailureCheckInterval, RequestFlush: edge.RequestFlush, MissReloadInterval: edge.MissReloadInterval}, logger)
	}
	p.edge, err = p.newEdge("http://lazycloud.localhost:"+p.port(), relayListener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	relayServer := grpc.NewServer()
	hostproto.RegisterEdgeRelayServer(relayServer, p.edge.RelayServer())
	p.client = &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, p.edgeAddr)
		},
		MaxIdleConnsPerHost: 1024,
	}}
	apiListener := listenLoopback(t)
	p.api = "http://" + apiListener.Addr().String()
	p.compute = compute.NewCompute(pool, p.execution, compute.Config{InstallURL: p.api})
	vault := secretstest.New(t, pool)
	if p.images, err = images.NewImages(pool, p.execution, vault, p.storage, imagesConfig()); err != nil {
		t.Fatal(err)
	}
	p.secrets = vault
	sshKeys := execution.NewSSHKeys(pool, vault)
	owners := api.Owners{
		Identity: ident, Control: p.control, Storage: p.storage, Execution: p.execution, Images: p.images, Compute: p.compute,
		Secrets: vault, Webhooks: callbacks.NewWebhooks(pool), Schedules: schedules.NewSchedules(pool, p.execution), Listener: listener, Edge: p.edge, SSH: sshKeys,
	}
	document, err := api.GetSpec()
	if err != nil {
		t.Fatal(err)
	}
	apiHandler, err := api.NewHandler(document, owners, api.Config{PublicURL: "http://127.0.0.1", AgentDistDir: opts.dist}, logger)
	if err != nil {
		t.Fatal(err)
	}
	containerAPI, err := api.NewContainerHandler(document, owners, api.Config{PublicURL: "http://127.0.0.1"}, logger)
	if err != nil {
		t.Fatal(err)
	}
	hosts, err := hostsession.NewServer(p.compute, p.execution, p.storage, p.images, listener, hostsession.Config{
		TouchInterval: 5 * time.Second, LayerLifetime: hostsession.LayerLifetime, ReplicaRecheck: hostsession.ReplicaRecheck,
		GrantAckWait: hostsession.GrantAckWait, Secrets: vault, ContainerAPI: containerAPI, Tracer: tel.Tracer(), SSH: sshKeys,
	}, logger)
	if err != nil {
		t.Fatal(err)
	}
	grpcServer := grpc.NewServer(append(hosts.ServerOptions(), tel.GRPCServerOption())...)
	hostproto.RegisterHostServiceServer(grpcServer, hosts)
	hostproto.RegisterHostDataServer(grpcServer, p.edge.DataServer(hostsession.HostFrom))
	grpcListener := listenLoopback(t)
	p.hosts = grpcListener.Addr().String()
	edgeServer := &http.Server{Handler: tel.EdgeHandler(p.edge), ReadHeaderTimeout: 10 * time.Second}
	apiServer := &http.Server{Handler: tel.HTTPHandler(apiHandler), ReadHeaderTimeout: 10 * time.Second}
	sched := scheduling.NewScheduling(pool, p.execution, logger)
	planWake, cancelWake := listener.Subscribe(database.ChannelExecution, "")
	deliveryConfig := callbacks.DefaultCallbackConfig()
	deliveryConfig.AllowPrivateTargets = true
	deliverer, err := callbacks.NewCallbacks(pool, vault, deliveryConfig, logger)
	if err != nil {
		t.Fatal(err)
	}
	deliveryWake, cancelDeliveryWake := listener.Subscribe(database.ChannelCallback, "")

	wg.Go(func() { _ = listener.Run(ctx) })
	wg.Go(func() { _ = p.edge.Run(ctx) })
	wg.Go(func() { _ = grpcServer.Serve(grpcListener) })
	wg.Go(func() { _ = relayServer.Serve(relayListener) })
	wg.Go(func() { _ = edgeServer.Serve(edgeListener) })
	wg.Go(func() { _ = apiServer.Serve(apiListener) })
	wg.Go(func() {
		defer cancelWake()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			passCtx, span := tel.Tracer().Start(ctx, telemetry.PassPrefix+"passes")
			if _, err := p.execution.Plan(passCtx, logger); err != nil && ctx.Err() == nil {
				t.Logf("plan: %v", err)
			}
			if _, err := p.execution.PlanServing(passCtx, logger); err != nil && ctx.Err() == nil {
				t.Logf("plan serving: %v", err)
			}
			if _, err := p.execution.PlanPods(passCtx, logger); err != nil && ctx.Err() == nil {
				t.Logf("plan pods: %v", err)
			}
			if _, err := sched.Place(passCtx); err != nil && ctx.Err() == nil {
				t.Logf("place: %v", err)
			}
			span.End()
			select {
			case <-ctx.Done():
				return
			case <-planWake:
			case <-ticker.C:
			}
		}
	})
	wg.Go(func() {
		defer cancelDeliveryWake()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			if _, err := deliverer.Deliver(ctx); err != nil && ctx.Err() == nil {
				t.Logf("deliver: %v", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-deliveryWake:
			case <-ticker.C:
			}
		}
	})
	wg.Go(func() {
		<-ctx.Done()
		hosts.Shutdown()
		p.edge.Shutdown()
		grpcServer.Stop()
		relayServer.Stop()
		_ = edgeServer.Close()
		_ = apiServer.Close()
		hosts.Wait()
	})

	if p.join, _, err = p.compute.CreateJoinToken(ctx, time.Hour); err != nil {
		t.Fatal(err)
	}
	socketDir, err := os.MkdirTemp("", "lcs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(socketDir) })
	p.socketDir = socketDir
	geesefs, err := filepath.Abs("../bin/geesefs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(geesefs); err != nil {
		geesefs = ""
	}
	p.geesefs = geesefs
	p.dirs = t.TempDir()
	// Cleanups run last first: this one stops everything before the
	// database and directories go.
	t.Cleanup(func() {
		cancel()
		wg.Wait()
		removeContainers(t, p.dirs)
	})
	return p
}

func (p *platform) dir() string {
	p.t.Helper()
	dir, err := os.MkdirTemp(p.dirs, "")
	if err != nil {
		p.t.Fatal(err)
	}
	return dir
}

func (p *platform) runAgent() {
	p.t.Helper()
	stateDir := p.dir()
	runtime := runtimeDir(p.t)
	tel := p.tel
	if p.agents++; p.agents > 1 {
		tel = nil
	}
	p.wg.Go(func() {
		err := agent.Run(p.ctx, agent.Config{
			Server: p.hosts, StateDir: stateDir, SocketDir: p.socketDir, JoinToken: p.join,
			RuntimeDir: runtime, SupervisorPath: supervisorBinary, OCIRuntime: imagefstest.OCIRuntime(),
			GeeseFSPath: p.geesefs, TrustBundle: tlsStore.CA, ServerPlaintext: true, BuildNetwork: "host",
			Labels: map[string]string{testLabel: p.t.Name()}, Version: "test", Logger: p.logger, Telemetry: tel, CommitAfter: agent.DefaultCommitAfter,
		})
		if err != nil && p.ctx.Err() == nil {
			p.t.Errorf("agent: %v", err)
		}
	})
}

func (p *platform) awaitHost() {
	p.t.Helper()
	ctx := p.t.Context()
	testkit.Eventually(p.t, "a host online with the managed image converted", func() bool {
		var host uuid.UUID
		if err := p.pool.QueryRow(ctx, "select id from hosts where state = 'online' limit 1").Scan(&host); err != nil {
			return false
		}
		_, err := p.images.ManagedPull(ctx, compute.HostID(host), pythonVersion)
		if err != nil && !errors.Is(err, images.ErrNotReady) {
			p.t.Fatalf("pull the managed image: %v", err)
		}
		return err == nil
	})
}

const settle = 3 * time.Minute

// removeContainers removes the workloads and their binds before the mount
// containers, so GeeseFS exits on SIGTERM and leaves no dead FUSE mount.
func removeContainers(t *testing.T, dirs string) {
	docker, err := client.New(client.FromEnv)
	if err != nil {
		t.Logf("docker client: %v", err)
		return
	}
	defer func() { _ = docker.Close() }()
	ctx := context.Background()
	list, err := docker.ContainerList(ctx, client.ContainerListOptions{
		All: true, Filters: client.Filters{}.Add("label", testLabel+"="+t.Name()),
	})
	if err != nil {
		t.Logf("list containers: %v", err)
		return
	}
	var platform []string
	for _, c := range list.Items {
		if c.Labels["lazycloud.kind"] == "" {
			_, _ = docker.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true})
		} else {
			platform = append(platform, c.ID)
		}
	}
	unmount(t, dirs, "/binds/")
	var stops sync.WaitGroup
	timeout := 10
	for _, id := range platform {
		stops.Go(func() {
			_, _ = docker.ContainerStop(ctx, id, client.ContainerStopOptions{Timeout: &timeout})
			_, _ = docker.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true})
		})
	}
	stops.Wait()
	unmount(t, dirs, "")
}

func unmount(t *testing.T, dirs, part string) {
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		t.Logf("list mounts: %v", err)
		return
	}
	for line := range strings.Lines(string(mounts)) {
		if point := strings.Fields(line)[4]; strings.HasPrefix(point, dirs+"/") && strings.Contains(point, part) {
			_ = unix.Unmount(point, unix.MNT_DETACH)
		}
	}
}

func (p *platform) upload(files map[string]string) string {
	p.t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for name, body := range files {
		f, err := w.Create(name)
		if err != nil {
			p.t.Fatal(err)
		}
		if _, err := io.WriteString(f, body); err != nil {
			p.t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		p.t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	digest := storage.Digest(sum)
	ctx := p.t.Context()
	for range 2 {
		up, err := p.storage.RegisterSource(ctx, p.workspace.ID, digest, int64(buf.Len()))
		if err != nil {
			p.t.Fatal(err)
		}
		if up.Present {
			return hex.EncodeToString(sum[:])
		}
		req, err := http.NewRequestWithContext(ctx, up.Upload.Method, up.Upload.URL, bytes.NewReader(buf.Bytes()))
		if err != nil {
			p.t.Fatal(err)
		}
		for k, v := range up.Upload.Headers {
			req.Header.Set(k, v)
		}
		req.ContentLength = int64(buf.Len())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			p.t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			p.t.Fatalf("upload source: %s", resp.Status)
		}
	}
	p.t.Fatal("source not stored after upload")
	return ""
}

func (p *platform) deploy(app string, specs ...apitypes.WorkloadSpec) apitypes.Deployment {
	p.t.Helper()
	d, err := p.control.Deploy(p.t.Context(), p.workspace.ID, app, apitypes.DeploymentRequest{Workloads: specs})
	if err != nil {
		p.t.Fatalf("deploy: %v", err)
	}
	return d
}

func (p *platform) describe(app string, kind apitypes.WorkloadKind, name string) apitypes.HttpUrls {
	p.t.Helper()
	ctx := p.t.Context()
	id, err := p.control.FindWorkload(ctx, p.workspace.ID, control.WorkloadRef{App: app, Kind: kind, Name: name})
	if err != nil {
		p.t.Fatalf("find %s: %v", name, err)
	}
	release, err := p.control.Release(ctx, p.workspace.ID, id, nil)
	if err != nil {
		p.t.Fatalf("release of %s: %v", name, err)
	}
	w, err := p.edge.HTTPUrls(ctx, p.workspace.Name, app, uuid.UUID(id), release)
	if err != nil {
		p.t.Fatalf("describe %s: %v", name, err)
	}
	return w
}

func (p *platform) request(method, url, token string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(p.t.Context(), method, url, body)
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return p.client.Do(req)
}

func (p *platform) call(method, url string, body string) (int, http.Header, string) {
	p.t.Helper()
	var reader io.Reader
	if body != "" {
		reader = bytes.NewBufferString(body)
	}
	resp, err := p.request(method, url, p.token, reader)
	if err != nil {
		p.t.Fatalf("%s %s: %v", method, url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		p.t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, string(data)
}

func spec(name, handler, source string, http *apitypes.HttpSpec) apitypes.WorkloadSpec {
	kind := apitypes.WorkloadKindFunction
	switch {
	case http == nil:
	case http.Kind == apitypes.HttpKindEndpoint:
		kind = apitypes.WorkloadKindEndpoint
	default:
		kind = apitypes.WorkloadKindAsgi
	}
	return apitypes.WorkloadSpec{
		Kind: kind, Name: name, Handler: new(handler), Source: apitypes.SourceRef{Sha256: source},
		Image:     apitypes.ImageSpec{PythonVersion: apitypes.N312},
		Resources: apitypes.Resources{CpuMillis: 250, MemoryMib: 256},
		Http:      http,
	}
}

func liveContainers(t *testing.T, pool *pgxpool.Pool, release uuid.UUID) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(t.Context(), `select count(*) from containers where release_id = $1 and state <> 'stopped'`, release).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (p *platform) apiCall(method, path string, body any, out any) int {
	p.t.Helper()
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			p.t.Fatal(err)
		}
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(p.t.Context(), method, p.api+path, reader)
	if err != nil {
		p.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+p.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		p.t.Fatal(err)
	}
	if out != nil && resp.StatusCode < 300 {
		if err := json.Unmarshal(data, out); err != nil {
			p.t.Fatalf("decode %s %s (%d): %v: %s", method, path, resp.StatusCode, err, data)
		}
	} else if resp.StatusCode >= 300 {
		p.t.Logf("%s %s: %d %s", method, path, resp.StatusCode, data)
	}
	return resp.StatusCode
}

func (p *platform) startEdge() string {
	p.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	traffic, relay := listenLoopback(p.t), listenLoopback(p.t)
	e, err := p.newEdge("http://lazycloud.localhost:"+p.port(), relay.Addr().String())
	if err != nil {
		p.t.Fatal(err)
	}
	relayServer := grpc.NewServer()
	hostproto.RegisterEdgeRelayServer(relayServer, e.RelayServer())
	server := &http.Server{Handler: e, ReadHeaderTimeout: 10 * time.Second}
	var wg sync.WaitGroup
	wg.Go(func() { _ = e.Run(ctx) })
	wg.Go(func() { _ = relayServer.Serve(relay) })
	wg.Go(func() { _ = server.Serve(traffic) })
	p.t.Cleanup(func() {
		cancel()
		_ = server.Close()
		relayServer.Stop()
		wg.Wait()
	})
	return traffic.Addr().String()
}
