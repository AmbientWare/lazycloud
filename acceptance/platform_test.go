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
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moby/moby/client"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"

	"github.com/AmbientWare/lazycloud/conformance"
	"github.com/AmbientWare/lazycloud/internal/agent"
	"github.com/AmbientWare/lazycloud/internal/agent/agenttest"
	"github.com/AmbientWare/lazycloud/internal/api"
	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/callbacks"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/control"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/databases"
	"github.com/AmbientWare/lazycloud/internal/databases/databasestest"
	"github.com/AmbientWare/lazycloud/internal/edge"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/hostsession"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/imagefs/imagefstest"
	"github.com/AmbientWare/lazycloud/internal/images"
	"github.com/AmbientWare/lazycloud/internal/observability"
	"github.com/AmbientWare/lazycloud/internal/platformimages"
	"github.com/AmbientWare/lazycloud/internal/schedules"
	"github.com/AmbientWare/lazycloud/internal/scheduling"
	"github.com/AmbientWare/lazycloud/internal/secrets"
	"github.com/AmbientWare/lazycloud/internal/secrets/secretstest"
	"github.com/AmbientWare/lazycloud/internal/storage"
	"github.com/AmbientWare/lazycloud/internal/storage/storagetest"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
	"github.com/AmbientWare/lazycloud/internal/testkit"
	"github.com/AmbientWare/lazycloud/internal/traffic/traffictest"
)

const pythonVersion = "3.12"

var suite *agenttest.Suite

var registry string

func pythonBase() string { return registry + "/release/python:" + pythonVersion + "-acceptance" }

var objectStore storage.Config

var tlsStore storagetest.HTTPS

var storeInReach string

const apiPrefix = "/api-at/"

func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

func runTests(m *testing.M) (code int) {
	ctx := context.Background()
	if err := conformance.UseRepositoryPrograms(".."); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	var err error
	if suite, err = agenttest.StartSuite(ctx, ".."); err != nil {
		fmt.Fprintln(os.Stderr, "acceptance tests cannot run on this machine:", err)
		return 1
	}
	defer func() {
		if err := suite.Close(); err != nil {
			fmt.Fprintln(os.Stderr, "acceptance tests:", err)
			code = max(code, 1)
		}
	}()
	address, stop, err := imagefstest.StartRegistry(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, "acceptance tests:", err)
		return 1
	}
	defer stop()
	registry = address
	if err := pushPythonBase(); err != nil {
		fmt.Fprintln(os.Stderr, "acceptance tests:", err)
		return 1
	}
	store, removeStore, err := storagetest.Open(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, "acceptance tests:", err)
		return 1
	}
	defer func() {
		if err := removeStore(ctx); err != nil {
			fmt.Fprintln(os.Stderr, "remove the test buckets:", err)
			code = max(code, 1)
		}
	}()
	objectStore = store
	if tlsStore, err = storagetest.OpenTLS(ctx, suite.Dir); err != nil {
		fmt.Fprintln(os.Stderr, "acceptance tests:", err)
		return 1
	}
	url, stopStore, err := serveStoreInReach(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, "acceptance tests:", err)
		return 1
	}
	defer stopStore()
	storeInReach = url
	code = m.Run()
	if err := imagefstest.RemovePulled(ctx, registry); err != nil {
		fmt.Fprintln(os.Stderr, "acceptance tests left images behind:", err)
		code = max(code, 1)
	}
	return code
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
	newEdge   func(url, relay string) (*edge.Edge, error)
	compute   *compute.Compute
	images    *images.Images
	schedules *schedules.Schedules
	hosts     string
	join      string
	dirs      string
	// agents counts the agents runAgent started: a Prometheus registry
	// refuses a second agent's metrics.
	agents int
	ctx    context.Context
	cancel context.CancelFunc
	wg     *sync.WaitGroup
	logger *slog.Logger
	tel    *telemetry.Telemetry
}

type serverOptions struct {
	dist         string
	storeInReach bool
	databases    bool
	observe      func(http.Handler) http.Handler
}

func (p *platform) in(t *testing.T) *platform {
	scoped := *p
	scoped.t = t
	return &scoped
}

func (p *platform) port() string {
	_, port, _ := net.SplitHostPort(p.edgeAddr)
	return port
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
		"-f", "deploy/images/docker-bake.hcl", "--set", target+".platform=linux/"+runtime.GOARCH, target, "--push")
	bake.Dir = ".."
	bake.Env = append(os.Environ(), "REGISTRY="+registry+"/release", "VERSION=acceptance")
	bake.Stdout, bake.Stderr = os.Stdout, os.Stderr
	if err := bake.Run(); err != nil {
		return fmt.Errorf("build the Python base: %w", err)
	}
	// A Docker Engine builder also keeps the image; the tests read the
	// registry's.
	_ = exec.CommandContext(context.Background(), "docker", "image", "rm", "-f", pythonBase()).Run()
	return nil
}

func (p *platform) finished(id string) apitypes.Task {
	p.t.Helper()
	ended := conformance.Bounded(p.t)
	for {
		var task apitypes.Task
		if status := p.apiCall(http.MethodGet, "/v1/workspaces/ws/tasks/"+id+"?wait_seconds=30", nil, &task); status != http.StatusOK {
			p.t.Fatalf("read the task: %d", status)
		}
		if task.Status != apitypes.TaskStatusQueued && task.Status != apitypes.TaskStatusRunning {
			return task
		}
		if ended.Err() != nil {
			p.t.Fatalf("task %s is still %s", id, task.Status)
		}
	}
}

func imagesConfig() images.Config {
	return images.Config{
		Registry: registry, Repository: "lazycloud", Insecure: true, ManagedBase: registry + "/release/python:{version}-acceptance",
		BuildCPU: 500, PlatformTransferBackoff: images.PlatformTransferBackoff,
	}
}

// convertImages converts the platform images and the managed image into the
// database every test's own is cloned from.
func convertImages(ctx context.Context, pool *pgxpool.Pool) error {
	started := time.Now()
	key, err := secrets.NewFileKey(make([]byte, 32))
	if err != nil {
		return err
	}
	owner, err := images.NewImages(pool, execution.NewExecution(pool), secrets.NewSecrets(pool, key),
		storage.NewStorage(pool, objectStore, compute.NewCompute(pool, nil, compute.Config{})), imagesConfig())
	if err != nil {
		return err
	}
	managed, err := owner.ManagedSource(ctx, pythonVersion)
	if err != nil {
		return err
	}
	converting, ctx := errgroup.WithContext(ctx)
	for _, reference := range slices.Concat(platformimages.All(), platformimages.Builds(), []string{managed}) {
		converting.Go(func() error { return owner.ConvertPlatformImage(ctx, reference, runtime.GOARCH) })
	}
	if err := converting.Wait(); err != nil {
		return err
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
	pool := dbtest.NewPrepared(t, "converted images", convertImages)
	ident := identity.NewIdentity(pool, identity.Config{PublicURL: "http://127.0.0.1"})
	if _, err := ident.CreateUser(t.Context(), "dev@lazycloud.test", false); err != nil {
		t.Fatal(err)
	}
	ws, err := ident.CreateWorkspace(t.Context(), "ws", "dev@lazycloud.test")
	if err != nil {
		t.Fatal(err)
	}
	token, err := ident.CreateToken(t.Context(), "dev@lazycloud.test", "", "test")
	if err != nil {
		t.Fatal(err)
	}
	return serve(t, pool, ws, token, opts)
}

func serveStoreInReach(ctx context.Context) (url string, stop func(), err error) {
	route, err := (&net.Dialer{}).DialContext(ctx, "udp4", "192.0.2.1:9")
	if err != nil {
		return "", nil, fmt.Errorf("find this machine's address: %w", err)
	}
	address, _, err := net.SplitHostPort(route.LocalAddr().String())
	if err = errors.Join(err, route.Close()); err != nil {
		return "", nil, fmt.Errorf("find this machine's address: %w", err)
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", net.JoinHostPort(address, "0"))
	if err != nil {
		return "", nil, fmt.Errorf("serve the object store: %w", err)
	}
	store := strings.TrimPrefix(objectStore.Endpoint, "http://")
	server := httptest.NewUnstartedServer(&httputil.ReverseProxy{
		// A signature covers the host and headers the caller sent.
		Transport: &http.Transport{DisableCompression: true},
		Rewrite: func(r *httputil.ProxyRequest) {
			r.Out.URL.Scheme, r.Out.URL.Host = "http", store
			if link, ok := strings.CutPrefix(r.In.URL.Path, apiPrefix); ok {
				host, path, _ := strings.Cut(link, "/")
				r.Out.URL.Host, r.Out.URL.Path, r.Out.URL.RawPath = host, "/"+path, ""
			}
		},
	})
	if err := server.Listener.Close(); err != nil {
		return "", nil, fmt.Errorf("serve the object store: %w", err)
	}
	server.Listener = listener
	server.Start()
	return server.URL, server.Close, nil
}

func serve(t *testing.T, pool *pgxpool.Pool, ws identity.Workspace, token string, opts serverOptions) *platform {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	tel, err := telemetry.StartFromEnv(ctx, "acceptance", "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tel.Shutdown(context.Background()) })
	apiListener := testkit.Listen(t)
	store := objectStore
	if opts.storeInReach {
		store.Endpoint = storeInReach
		store.Links = storage.Links{URL: storeInReach + apiPrefix + apiListener.Addr().String() + api.LinksPath, Key: []byte("acceptance")}
	}
	var fleet compute.Fleet
	if opts.databases {
		fleet = databasestest.ComputeFleet()
		store.BlockVolumes, _ = databasestest.BlockVolumes(t)
	}
	p := &platform{
		t: t, pool: pool, control: control.NewControl(pool), storage: storage.NewStorage(pool, store, compute.NewCompute(pool, nil, compute.Config{Fleet: fleet})),
		execution: execution.NewExecution(pool), ctx: ctx, cancel: cancel, wg: &wg, logger: logger, tel: tel, workspace: ws, token: token,
	}
	p.execution.RemoveArchive = p.storage.DeleteSnapshot
	p.schedules = schedules.NewSchedules(pool, p.execution)
	ident := identity.NewIdentity(pool, identity.Config{PublicURL: "http://127.0.0.1"})

	listener := database.NewListener(pool, logger, append(api.Channels(), database.ChannelHost, database.ChannelPodNames, database.ChannelExecution)...)
	edgeListener, relayListener := testkit.Listen(t), testkit.Listen(t)
	p.edgeAddr = edgeListener.Addr().String()
	podTickets, podTicketSigner, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	p.newEdge = func(url, relay string) (*edge.Edge, error) {
		return edge.NewEdge(pool, ident, p.execution, listener, edge.Config{URL: url, RelayAddress: relay, SessionPool: pool, FailureCheckInterval: edge.FailureCheckInterval, RequestFlush: edge.RequestFlush, MissReloadInterval: edge.MissReloadInterval, PodTicketKey: podTicketSigner}, logger)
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
	p.api = "http://" + apiListener.Addr().String()
	p.compute = compute.NewCompute(pool, p.execution, compute.Config{InstallURL: p.api, Fleet: fleet})
	vault := secretstest.New(t, pool)
	if p.images, err = images.NewImages(pool, p.execution, vault, p.storage, imagesConfig()); err != nil {
		t.Fatal(err)
	}
	p.secrets = vault
	sshKeys := execution.NewSSHKeys(pool, vault)
	obs := observability.NewObservability(pool, nil, logger)
	changes, err := observability.NewChanges(pool, observability.DefaultChangesConfig(), nil, logger)
	if err != nil {
		t.Fatal(err)
	}
	owners := api.Owners{
		Identity: ident, Control: p.control, Storage: p.storage, Execution: p.execution, Images: p.images, Compute: p.compute,
		Secrets: vault, Webhooks: callbacks.NewWebhooks(pool), Schedules: p.schedules, Listener: listener, Edge: p.edge, SSH: sshKeys,
		Observability: obs, Changes: changes,
		Databases: databases.NewDatabases(pool, p.storage, p.compute, p.execution, vault, databases.DefaultConfig()),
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
	if opts.observe != nil {
		apiHandler, containerAPI = opts.observe(apiHandler), opts.observe(containerAPI)
	}
	hosts, err := hostsession.NewServer(p.compute, p.execution, p.storage, p.images, listener, hostsession.Config{
		TouchInterval: 5 * time.Second, LayerLifetime: hostsession.LayerLifetime, ReplicaRecheck: hostsession.ReplicaRecheck,
		GrantAckWait: hostsession.GrantAckWait, ResizeAckWait: hostsession.ResizeAckWait, PodTicketKey: podTickets, Secrets: vault, ContainerAPI: containerAPI, Tracer: tel.Tracer(), SSH: sshKeys,
		Observability: obs,
	}, logger)
	if err != nil {
		t.Fatal(err)
	}
	grpcServer := grpc.NewServer(append(hosts.ServerOptions(), tel.GRPCServerOption())...)
	hostproto.RegisterHostServiceServer(grpcServer, hosts)
	hostproto.RegisterHostDataServer(grpcServer, p.edge.DataServer(hostsession.HostFrom))
	grpcListener := testkit.Listen(t)
	p.hosts = grpcListener.Addr().String()
	edgeServer := &http.Server{Handler: tel.EdgeHandler(p.edge), ReadHeaderTimeout: 10 * time.Second, ConnContext: edge.ConnContext}
	apiServer := &http.Server{Handler: tel.HTTPHandler(apiHandler, logger), ReadHeaderTimeout: 10 * time.Second, ConnContext: edge.ConnContext}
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
	wg.Go(func() { _ = changes.Run(ctx) })
	wg.Go(func() { _ = obs.RunIngest(ctx) })
	wg.Go(func() { _ = obs.RunStartedPublisher(ctx) })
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
			if err := p.execution.TimeOutAttempts(passCtx, logger); err != nil && ctx.Err() == nil {
				t.Logf("attempt deadlines: %v", err)
			}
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
	p.socketDir = testkit.ShortDir(t)
	p.dirs = t.TempDir()
	// Cleanups run last first: this one stops everything before the
	// database and directories go.
	t.Cleanup(p.stop)
	return p
}

func (p *platform) stop() {
	p.cancel()
	p.wg.Wait()
	p.removeContainers()
}

func (p *platform) restart() *platform {
	p.t.Helper()
	p.stop()
	next := serve(p.t, p.pool, p.workspace, p.token, serverOptions{})
	next.runAgent()
	return next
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
			RuntimeDir: runtime, SupervisorPath: suite.Supervisor, TrafficPath: suite.Traffic, OCIRuntime: imagefstest.OCIRuntime(),
			GeeseFSPath: suite.GeeseFS, TrustBundle: tlsStore.CA, ServerPlaintext: true, BuildNetwork: "host",
			Labels: map[string]string{imagefstest.Label: p.t.Name()}, Version: "test", Logger: p.logger, Telemetry: tel, CommitAfter: agent.DefaultCommitAfter,
		})
		if err != nil && p.ctx.Err() == nil {
			p.t.Errorf("agent: %v", err)
		}
	})
}

func (p *platform) awaitHost(gone ...uuid.UUID) {
	p.t.Helper()
	ctx := p.t.Context()
	testkit.Eventually(p.t, "a host online with the managed image converted", func() bool {
		var host uuid.UUID
		if err := p.pool.QueryRow(ctx, "select id from hosts where state = 'online' and id <> all(coalesce($1::uuid[], '{}')) limit 1", gone).Scan(&host); err != nil {
			return false
		}
		_, err := p.images.ManagedPull(ctx, compute.HostID(host), pythonVersion)
		if err != nil && !errors.Is(err, images.ErrNotReady) {
			p.t.Fatalf("pull the managed image: %v", err)
		}
		return err == nil
	})
}

func (p *platform) removeContainers() {
	docker, err := client.New(client.FromEnv)
	if err != nil {
		p.t.Errorf("docker client: %v", err)
		return
	}
	defer func() { _ = docker.Close() }()
	if err := traffictest.Kill(context.Background(), p.socketDir); err != nil {
		p.t.Error(err)
	}
	if err := agenttest.RemoveContainers(context.Background(), docker, imagefstest.Label+"="+p.t.Name(), p.dirs); err != nil {
		p.t.Error(err)
	}
}

func (p *platform) upload(files map[string]string) string {
	p.t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for name, body := range files {
		header := &zip.FileHeader{Name: name, Method: zip.Deflate}
		header.SetMode(0o755)
		f, err := w.CreateHeader(header)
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
	ctx, cancel := context.WithTimeout(p.t.Context(), testkit.WaitLimit)
	p.t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, method, url, body)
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
		kind = apitypes.WorkloadKindWeb
	}
	return apitypes.WorkloadSpec{
		Kind: kind, Name: name, Runtime: new(apitypes.Python), Handler: new(handler), Source: apitypes.SourceRef{Sha256: source},
		Image:     apitypes.ImageSpec{PythonVersion: new(apitypes.N312)},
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
	traffic, relay := testkit.Listen(p.t), testkit.Listen(p.t)
	e, err := p.newEdge("http://lazycloud.localhost:"+p.port(), relay.Addr().String())
	if err != nil {
		p.t.Fatal(err)
	}
	relayServer := grpc.NewServer()
	hostproto.RegisterEdgeRelayServer(relayServer, e.RelayServer())
	server := &http.Server{Handler: e, ReadHeaderTimeout: 10 * time.Second, ConnContext: edge.ConnContext}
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
