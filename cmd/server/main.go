// Command server serves the public API and the host connection, and runs
// administrative bootstrap commands.
//
//	server [serve] [flags]      serve HTTP and gRPC (migrates first)
//	server migrate              apply database migrations
//	server admin <command>      create-user, create-workspace, create-token, create-session, set-complimentary, create-join-token, publish-agent-release
//
// On SIGTERM the server reports not ready on /readyz, keeps serving for the
// drain delay so load balancers stop routing to it, then ends host sessions
// and gives open requests the shutdown grace to finish.
package main

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/AmbientWare/lazycloud/internal/api"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/callbacks"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/control"
	"github.com/AmbientWare/lazycloud/internal/cpu"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/databases"
	"github.com/AmbientWare/lazycloud/internal/edge"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/hostsession"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/images"
	"github.com/AmbientWare/lazycloud/internal/notifications"
	"github.com/AmbientWare/lazycloud/internal/observability"
	"github.com/AmbientWare/lazycloud/internal/platformimages"
	"github.com/AmbientWare/lazycloud/internal/schedules"
	"github.com/AmbientWare/lazycloud/internal/secrets"
	"github.com/AmbientWare/lazycloud/internal/storage"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

// A request may wait RequestTimeout for its answer to start; the rest is for
// the answer. Pod termination grace must cover the drain delay plus
// shutdownGrace.
const shutdownGrace = control.RequestTimeout + 10*time.Second

// version is stamped by the image build with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Stdout)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "server:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer) error {
	command := "serve"
	if len(args) > 0 && args[0] != "" && args[0][0] != '-' {
		command, args = args[0], args[1:]
	}
	switch command {
	case "serve":
		return serve(ctx, args)
	case "migrate":
		fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
		dbURL := databaseFlag(fs)
		sessionURL := sessionFlag(fs)
		if err := fs.Parse(args); err != nil {
			return fmt.Errorf("parse flags: %w", err)
		}
		// The migration lock belongs to a session.
		return withPool(ctx, cmp.Or(*sessionURL, *dbURL), func(pool *pgxpool.Pool) error { return database.Migrate(ctx, pool) })
	case "admin":
		return admin(ctx, args, out)
	}
	return fmt.Errorf("unknown command %q; want serve, migrate or admin", command)
}

func env(name, fallback string) string {
	if v, ok := os.LookupEnv(name); ok {
		return v
	}
	return fallback
}

// credential is a flag value whose default comes from the environment and
// never prints: -help shows each flag's default, and these hold passwords.
type credential struct{ value *string }

func (c credential) String() string { return "" }

func (c credential) Set(v string) error {
	*c.value = v
	return nil
}

func credentialVar(fs *flag.FlagSet, p *string, name, key, usage string) {
	*p = os.Getenv(key)
	fs.Var(credential{p}, name, usage)
}

func databaseFlag(fs *flag.FlagSet) *string {
	var url string
	credentialVar(fs, &url, "database-url", "LAZYCLOUD_DATABASE_URL", "PostgreSQL `URL` (LAZYCLOUD_DATABASE_URL)")
	return &url
}

func sessionFlag(fs *flag.FlagSet) *string {
	var url string
	credentialVar(fs, &url, "database-session-url", "LAZYCLOUD_DATABASE_SESSION_URL",
		"direct PostgreSQL `URL` of connections that hold session state; empty uses -database-url (LAZYCLOUD_DATABASE_SESSION_URL)")
	return &url
}

func withPool(ctx context.Context, url string, fn func(*pgxpool.Pool) error) error {
	if url == "" {
		return errors.New("the database URL is required: set LAZYCLOUD_DATABASE_URL or -database-url")
	}
	pool, err := database.Open(ctx, url)
	if err != nil {
		return err
	}
	defer pool.Close()
	return fn(pool)
}

type serveConfig struct {
	databaseURL   *string
	httpAddr      string
	grpcAddr      string
	healthAddr    string
	sessionURL    *string
	objectStore   storage.Config
	imageTemplate string
	secretsKey    string
	identity      identity.Config
	api           api.Config
	images        images.Config
	buildCPU      string
	compute       compute.Config
	grpcCert      string
	grpcKey       string
	drainDelay    time.Duration
	edgeAddr      string
	edgeURL       string
	relayAddr     string
	relayURL      string
	cloudflare    struct{ zone, token string }
	tcp           struct{ addr, url, cert, key string }
}

func serve(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	cfg := serveConfig{images: images.ConfigFromEnv()}
	cfg.databaseURL = databaseFlag(fs)
	cfg.sessionURL = sessionFlag(fs)
	fs.StringVar(&cfg.httpAddr, "http-addr", env("LAZYCLOUD_HTTP_ADDR", "127.0.0.1:8080"), "public API address (LAZYCLOUD_HTTP_ADDR)")
	fs.StringVar(&cfg.grpcAddr, "grpc-addr", env("LAZYCLOUD_GRPC_ADDR", "127.0.0.1:8081"), "host connection address (LAZYCLOUD_GRPC_ADDR)")
	fs.StringVar(&cfg.healthAddr, "health-addr", env("LAZYCLOUD_HEALTH_ADDR", ""), "address of /healthz and /readyz, unset for none (LAZYCLOUD_HEALTH_ADDR)")
	fs.StringVar(&cfg.buildCPU, "build-cpu", env("LAZYCLOUD_BUILD_CPU", "4"), "CPUs a build container reserves (LAZYCLOUD_BUILD_CPU)")
	fs.StringVar(&cfg.imageTemplate, "image-template", env("LAZYCLOUD_IMAGE_TEMPLATE", ""), "the platform's Python base image, {version} replaced with a minor version (LAZYCLOUD_IMAGE_TEMPLATE)")
	fs.StringVar(&cfg.secretsKey, "secrets-key-file", env("LAZYCLOUD_SECRETS_KEY_FILE", ""), "32-byte master key file that wraps secret data keys (LAZYCLOUD_SECRETS_KEY_FILE)")
	fs.StringVar(&cfg.identity.PublicURL, "public-url", env("LAZYCLOUD_PUBLIC_URL", "http://127.0.0.1:8080"), "dashboard origin for sign-in, device login and invitation links (LAZYCLOUD_PUBLIC_URL)")
	fs.StringVar(&cfg.identity.WorkOS.ClientID, "workos-client-id", env("LAZYCLOUD_WORKOS_CLIENT_ID", ""), "WorkOS client id for dashboard sign-in (LAZYCLOUD_WORKOS_CLIENT_ID)")
	fs.StringVar(&cfg.api.ClientReleaseVersion, "client-release-version", env("LAZYCLOUD_CLIENT_RELEASE_VERSION", ""), "CLI version older clients are told to update to (LAZYCLOUD_CLIENT_RELEASE_VERSION)")
	fs.StringVar(&cfg.images.Registry, "image-registry", cfg.images.Registry, "registry host[:port] that builds publish to; an ECR host without LAZYCLOUD_IMAGE_REGISTRY_USERNAME logs in with AWS credentials (LAZYCLOUD_IMAGE_REGISTRY)")
	fs.StringVar(&cfg.images.Repository, "image-repository", cfg.images.Repository, "path under the registry for images and build cache (LAZYCLOUD_IMAGE_REPOSITORY)")
	fs.BoolVar(&cfg.images.Insecure, "image-registry-insecure", cfg.images.Insecure, "the image registry speaks plain HTTP (LAZYCLOUD_IMAGE_REGISTRY_INSECURE)")
	fs.StringVar(&cfg.edgeAddr, "edge-addr", env("LAZYCLOUD_EDGE_ADDR", "127.0.0.1:8082"), "workload traffic address (LAZYCLOUD_EDGE_ADDR)")
	fs.StringVar(&cfg.edgeURL, "edge-url", env("LAZYCLOUD_EDGE_URL", "http://lazycloud.localhost:8082"), "public base URL workloads answer under (LAZYCLOUD_EDGE_URL)")
	fs.StringVar(&cfg.relayAddr, "edge-relay-addr", env("LAZYCLOUD_EDGE_RELAY_ADDR", "127.0.0.1:8083"),
		"address other servers' edges relay requests to, inside the cluster (LAZYCLOUD_EDGE_RELAY_ADDR)")
	fs.StringVar(&cfg.relayURL, "edge-relay-advertise", env("LAZYCLOUD_EDGE_RELAY_ADVERTISE", ""),
		"host:port other servers reach the relay address at, such as the pod IP; defaults to -edge-relay-addr (LAZYCLOUD_EDGE_RELAY_ADVERTISE)")
	fs.StringVar(&cfg.tcp.addr, "edge-tcp-addr", env("LAZYCLOUD_EDGE_TCP_ADDR", ""), "TCP pod traffic address, unset for none (LAZYCLOUD_EDGE_TCP_ADDR)")
	fs.StringVar(&cfg.tcp.url, "edge-tcp-url", env("LAZYCLOUD_EDGE_TCP_URL", ""), "public tls://host:port TCP pods answer under (LAZYCLOUD_EDGE_TCP_URL)")
	fs.StringVar(&cfg.tcp.cert, "edge-tcp-cert", env("LAZYCLOUD_EDGE_TCP_CERT", ""), "PEM certificate for *.<tcp host> (LAZYCLOUD_EDGE_TCP_CERT)")
	fs.StringVar(&cfg.tcp.key, "edge-tcp-key", env("LAZYCLOUD_EDGE_TCP_KEY", ""), "PEM private key for -edge-tcp-cert (LAZYCLOUD_EDGE_TCP_KEY)")
	fs.StringVar(&cfg.cloudflare.zone, "cloudflare-zone-id", env("LAZYCLOUD_CLOUDFLARE_ZONE_ID", ""), "Cloudflare for SaaS zone for custom domains (LAZYCLOUD_CLOUDFLARE_ZONE_ID)")
	fs.StringVar(&cfg.compute.ServerAddress, "agent-server-addr", env("LAZYCLOUD_AGENT_SERVER_ADDR", ""), "host:port agents dial; defaults to -grpc-addr (LAZYCLOUD_AGENT_SERVER_ADDR)")
	fs.StringVar(&cfg.grpcCert, "grpc-tls-cert", env("LAZYCLOUD_GRPC_TLS_CERT", ""), "PEM certificate chain the host connection serves; empty serves plaintext for loopback or a TLS-terminating ingress (LAZYCLOUD_GRPC_TLS_CERT)")
	fs.StringVar(&cfg.grpcKey, "grpc-tls-key", env("LAZYCLOUD_GRPC_TLS_KEY", ""), "PEM private key for -grpc-tls-cert (LAZYCLOUD_GRPC_TLS_KEY)")
	fs.StringVar(&cfg.compute.InstallURL, "install-url", env("LAZYCLOUD_INSTALL_URL", ""), "origin hosts download the agent from; defaults to -public-url (LAZYCLOUD_INSTALL_URL)")
	fs.StringVar(&cfg.api.AgentDistDir, "agent-dist-dir", env("LAZYCLOUD_AGENT_DIST_DIR", ""), "agent release archives by version (LAZYCLOUD_AGENT_DIST_DIR)")
	drainDelay := fs.String("drain-delay", env("LAZYCLOUD_DRAIN_DELAY", "0s"), "time to keep serving after SIGTERM while /readyz reports draining (LAZYCLOUD_DRAIN_DELAY)")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("parse flags: %w", err)
	}
	var err error
	if cfg.drainDelay, err = time.ParseDuration(*drainDelay); err != nil || cfg.drainDelay < 0 {
		return fmt.Errorf("drain delay %q is not a non-negative duration", *drainDelay)
	}
	if cfg.compute.ServerAddress == "" {
		cfg.compute.ServerAddress = cfg.grpcAddr
	}
	if (cfg.grpcCert == "") != (cfg.grpcKey == "") {
		return errors.New("set both -grpc-tls-cert and -grpc-tls-key, or neither")
	}
	cfg.compute.ServerPlaintext = compute.PlaintextAgents(cfg.compute.ServerAddress, cfg.grpcCert != "")
	cfg.identity.PublicURL = strings.TrimRight(cfg.identity.PublicURL, "/")
	cfg.compute.InstallURL = strings.TrimRight(cmp.Or(cfg.compute.InstallURL, cfg.identity.PublicURL), "/")
	fleet, err := compute.LoadFleet(ctx, os.Getenv)
	if err != nil {
		return err
	}
	if fleet.PrincipalARN != "" && fleet.TemplateBucket == "" {
		return errors.New("AWS account connections need LAZYCLOUD_AWS_TEMPLATE_BUCKET, the bucket the connection template is published to")
	}
	cfg.compute.Fleet = fleet
	if cfg.objectStore, err = storage.ConfigFromEnv(fleet); err != nil {
		return err
	}
	if err := cfg.images.LoadRegistryAuth(ctx); err != nil {
		return err
	}
	if !strings.Contains(cfg.imageTemplate, "{version}") {
		return errors.New("the managed image template is required: set LAZYCLOUD_IMAGE_TEMPLATE or -image-template to the Python base images deploy/images/python builds, with {version} for the minor version")
	}
	cfg.images.ManagedBase = cfg.imageTemplate
	buildCPU, err := cpu.ParseCores(cfg.buildCPU)
	if err != nil {
		return fmt.Errorf("build CPU: %w", err)
	}
	cfg.images.BuildCPU = buildCPU
	readSecretsFromEnvNotFlags(&cfg)
	cfg.api.PublicURL = cfg.identity.PublicURL
	if cfg.secretsKey == "" {
		return errors.New("the secrets key file is required: set LAZYCLOUD_SECRETS_KEY_FILE or -secrets-key-file")
	}
	logger, err := telemetry.LoggerFromEnv("server", telemetry.LogText)
	if err != nil {
		return err
	}
	tel, err := telemetry.StartFromEnv(ctx, "server", "")
	if err != nil {
		return err
	}
	defer func() { _ = tel.Shutdown(context.WithoutCancel(ctx)) }()
	pool, session, closePools, err := database.OpenMigrated(ctx, *cfg.databaseURL, *cfg.sessionURL)
	if err != nil {
		return err
	}
	defer closePools()
	var ls listeners
	defer func() { ls.close() }()
	lc := net.ListenConfig{KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: 15 * time.Second, Interval: 5 * time.Second, Count: 3}}
	for _, l := range []struct {
		addr string
		into *net.Listener
	}{{cfg.httpAddr, &ls.http}, {cfg.grpcAddr, &ls.grpc}, {cfg.healthAddr, &ls.health}, {cfg.edgeAddr, &ls.edge}, {cfg.relayAddr, &ls.relay}, {cfg.tcp.addr, &ls.tcp}} {
		if l.addr == "" {
			continue
		}
		if *l.into, err = lc.Listen(ctx, "tcp", l.addr); err != nil {
			return fmt.Errorf("listen on %s: %w", l.addr, err)
		}
	}
	return serveWith(ctx, pool, session, cfg, tel, logger, ls)
}

func readSecretsFromEnvNotFlags(cfg *serveConfig) {
	cfg.identity.WorkOS.APIKey = os.Getenv("LAZYCLOUD_WORKOS_API_KEY")
	cfg.api.ResendWebhookSecret = os.Getenv("LAZYCLOUD_RESEND_WEBHOOK_SECRET")
	cfg.cloudflare.token = os.Getenv("LAZYCLOUD_CLOUDFLARE_API_TOKEN")
}

type listeners struct {
	http, grpc, health, edge, relay, tcp net.Listener
}

func (ls listeners) close() {
	for _, l := range []net.Listener{ls.http, ls.grpc, ls.health, ls.edge, ls.relay, ls.tcp} {
		if l != nil {
			_ = l.Close()
		}
	}
}

func serveWith(ctx context.Context, pool, session *pgxpool.Pool, cfg serveConfig, tel *telemetry.Telemetry, logger *slog.Logger, ls listeners) error {
	tel.RegisterPool(pool)
	obs := observability.NewObservability(pool, tel.Registry, logger)
	changes, err := observability.NewChanges(session, observability.DefaultChangesConfig(), tel.Registry, logger)
	if err != nil {
		return fmt.Errorf("change streams: %w", err)
	}
	listener := database.NewListener(session, logger, database.ChannelHost, database.ChannelPodNames, database.ChannelTask, database.ChannelTaskFinished,
		database.ChannelClaim, database.ChannelLogs, database.ChannelImageBuild, database.ChannelImageBuildLog, storage.ChannelQueue,
		execution.ChannelContainerLog, database.ChannelContainerOp, databases.Channel, identity.ChannelAccess)
	masterKey, err := secrets.LoadFileKey(cfg.secretsKey)
	if err != nil {
		return err
	}
	cfg.objectStore.BrowserOrigin = cfg.identity.PublicURL
	cfg.objectStore.Links = storage.Links{
		URL: cfg.identity.PublicURL + api.LinksPath, Key: masterKey.Derive("lazycloud download links"),
	}
	exec := execution.NewExecution(pool)
	comp := compute.NewCompute(pool, exec, cfg.compute)
	store := storage.NewStorage(pool, cfg.objectStore, comp)
	exec.RemoveArchive = store.DeleteSnapshot
	if err := store.AllowBrowserAccess(ctx); err != nil {
		logger.WarnContext(ctx, "dashboard transfers of artifacts will fail", "error", err)
	}
	vault := secrets.NewSecrets(pool, masterKey)
	cfg.images.PlatformTransferBackoff = images.PlatformTransferBackoff
	im, err := images.NewImages(pool, exec, vault, store, cfg.images)
	if err != nil {
		return err
	}
	ident := identity.NewIdentity(pool, cfg.identity)
	if cfg.identity.WorkOS.ClientID == "" || cfg.identity.WorkOS.APIKey == "" {
		logger.WarnContext(ctx, "dashboard sign-in is unavailable: set LAZYCLOUD_WORKOS_CLIENT_ID and LAZYCLOUD_WORKOS_API_KEY")
	}
	billingConfig := billing.ConfigFromEnv(cfg.identity.PublicURL, session)
	bill := billing.NewBilling(pool, billingConfig, logger)
	if billingConfig.Stripe.SecretKey == "" {
		logger.WarnContext(ctx, "payments are unavailable: set LAZYCLOUD_STRIPE_API_KEY and LAZYCLOUD_STRIPE_WEBHOOK_SECRET")
	}
	relayURL := cfg.relayURL
	if relayURL == "" {
		relayURL = cfg.relayAddr
	}
	podTicketKey := ed25519.NewKeyFromSeed(masterKey.Derive("lazycloud pod tickets"))
	edgeConfig := edge.Config{
		URL: cfg.edgeURL, RelayAddress: relayURL, TCPURL: cfg.tcp.url, SessionPool: session, FailureCheckInterval: edge.FailureCheckInterval, RequestFlush: edge.RequestFlush, MissReloadInterval: edge.MissReloadInterval,
		PodTicketKey: podTicketKey,
	}
	var tcpConfig edge.TCPConfig
	if ls.tcp != nil {
		if cfg.tcp.url == "" || cfg.tcp.cert == "" || cfg.tcp.key == "" {
			return errors.New("-edge-tcp-addr needs -edge-tcp-url, -edge-tcp-cert and -edge-tcp-key")
		}
		cert, err := tls.LoadX509KeyPair(cfg.tcp.cert, cfg.tcp.key)
		if err != nil {
			return fmt.Errorf("load TCP pod certificate: %w", err)
		}
		tcpConfig = edge.TCPConfig{URL: cfg.tcp.url, Certificate: cert, Tracer: tel.Tracer()}
	}
	if cfg.cloudflare.zone != "" && cfg.cloudflare.token != "" {
		edgeConfig.Domains = edge.NewCloudflare(edge.CloudflareAPI, cfg.cloudflare.zone, cfg.cloudflare.token, logger)
	}
	edges, err := edge.NewEdge(pool, ident, exec, listener, edgeConfig, logger)
	if err != nil {
		return err
	}
	sshKeys := execution.NewSSHKeys(pool, vault)
	databaseConfig := databases.DefaultConfig()
	if ls.tcp != nil {
		address, err := edge.ParseTCPAddress(cfg.tcp.url)
		if err != nil {
			return err
		}
		databaseConfig.Public = &address
	}
	managed := databases.NewDatabases(pool, store, comp, exec, vault, databaseConfig)
	owners := api.Owners{
		Identity: ident, Control: control.NewControl(pool), Storage: store,
		Execution: exec, Images: im, Notifications: notifications.NewNotifications(pool, nil, logger),
		Secrets: vault, Webhooks: callbacks.NewWebhooks(pool), Schedules: schedules.NewSchedules(pool, exec), Billing: bill, Listener: listener, Compute: comp,
		Observability: obs, Changes: changes, Edge: edges, SSH: sshKeys,
		Databases: managed,
	}
	document, err := api.GetSpec()
	if err != nil {
		return fmt.Errorf("load openapi document: %w", err)
	}
	handler, err := api.NewHandler(document, owners, cfg.api, logger)
	if err != nil {
		return err
	}
	containerAPI, err := api.NewContainerHandler(document, owners, cfg.api, logger)
	if err != nil {
		return err
	}
	hostTraces, err := tel.HostTraces(logger)
	if err != nil {
		return err
	}
	hostEgress := billing.NewHostEgress(pool, logger)
	hosts, err := hostsession.NewServer(comp, exec, store, im, listener, hostsession.Config{
		TouchInterval: compute.TouchInterval, LayerLifetime: hostsession.LayerLifetime, ReplicaRecheck: hostsession.ReplicaRecheck,
		GrantAckWait: hostsession.GrantAckWait, ResizeAckWait: hostsession.ResizeAckWait, PodTicketKey: podTicketKey.Public().(ed25519.PublicKey), Secrets: vault, ContainerAPI: containerAPI, Observability: obs, SSH: sshKeys,
		Egress: hostEgress, Databases: managed, DatabaseNodeHold: hostsession.DatabaseNodeHold,
		Registerer: tel.Registry, Tracer: tel.Tracer(), Traces: hostTraces,
	}, logger)
	if err != nil {
		return err
	}
	hosts.ConvertAtStart(slices.Concat(platformimages.Agent(false), platformimages.Builds()), compute.FleetArchitectures(false), platformimages.DatabaseHost(), compute.FleetArchitectures(true)) //nolint:contextcheck // Conversions run under the host service's lifetime.
	grpcOptions := append(hosts.ServerOptions(), tel.GRPCServerOption())
	if cfg.grpcCert != "" {
		creds, err := credentials.NewServerTLSFromFile(cfg.grpcCert, cfg.grpcKey)
		if err != nil {
			return fmt.Errorf("load host connection certificate: %w", err)
		}
		grpcOptions = append(grpcOptions, grpc.Creds(creds))
	}
	grpcServer := grpc.NewServer(grpcOptions...)
	hostproto.RegisterHostServiceServer(grpcServer, hosts)
	hostproto.RegisterHostDataServer(grpcServer, edges.DataServer(hostsession.HostFrom))
	var openRequests sync.WaitGroup
	edgeServer := &http.Server{Handler: counted(&openRequests, tel.EdgeHandler(edges)), ReadHeaderTimeout: 10 * time.Second, ConnContext: edge.ConnContext}
	relayServer := grpc.NewServer()
	hostproto.RegisterEdgeRelayServer(relayServer, edges.RelayServer())
	probes := &health{}
	httpServer := &http.Server{Handler: counted(&openRequests, tel.HTTPHandler(handler, logger)), ReadHeaderTimeout: 10 * time.Second, ConnContext: edge.ConnContext}
	logger.InfoContext(ctx, "serving", "version", version, "http", ls.http.Addr().String(), "grpc", ls.grpc.Addr().String(),
		"edge", ls.edge.Addr().String(), "edge_url", cfg.edgeURL, "edge_relay", ls.relay.Addr().String())

	g, gctx := errgroup.WithContext(ctx)
	outlivesServers, stopAfterServers := context.WithCancel(context.WithoutCancel(ctx))
	defer stopAfterServers()
	g.Go(func() error { return listener.Run(outlivesServers) })
	streamChanges, endChanges := context.WithCancel(outlivesServers)
	defer endChanges()
	g.Go(func() error { return changes.Run(streamChanges) })
	g.Go(func() error { return obs.RunIngest(outlivesServers) })
	g.Go(func() error { return hostEgress.Run(outlivesServers) })
	g.Go(func() error { return obs.RunStartedPublisher(outlivesServers) })
	g.Go(func() error { return tel.ServeMetrics(outlivesServers, logger) })
	g.Go(func() error { return hostTraces.Run(outlivesServers) })
	g.Go(func() error { return ident.RunTokenUse(outlivesServers, logger) })
	g.Go(func() error { return comp.RunTemplatePublisher(gctx, logger) })
	g.Go(func() error { return compute.RunServerHeartbeat(gctx, pool, logger) })
	g.Go(func() error { return edges.Run(outlivesServers) })
	g.Go(func() error {
		if err := edgeServer.Serve(ls.edge); !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("serve edge: %w", err)
		}
		return nil
	})
	tcpConnections, endTCP := context.WithCancel(context.WithoutCancel(ctx))
	defer endTCP()
	tcpServed := make(chan struct{})
	g.Go(func() error {
		defer close(tcpServed)
		if ls.tcp == nil {
			return nil
		}
		return edges.ServeTCP(tcpConnections, ls.tcp, tcpConfig)
	})
	g.Go(func() error {
		if err := relayServer.Serve(ls.relay); err != nil {
			return fmt.Errorf("serve edge relay: %w", err)
		}
		return nil
	})
	g.Go(func() error {
		if err := httpServer.Serve(ls.http); !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("serve http: %w", err)
		}
		return nil
	})
	g.Go(func() error {
		if err := grpcServer.Serve(ls.grpc); err != nil {
			return fmt.Errorf("serve grpc: %w", err)
		}
		return nil
	})
	var healthServer *http.Server
	if ls.health != nil {
		healthServer = &http.Server{Handler: probes.handler(), ReadHeaderTimeout: 5 * time.Second}
		g.Go(func() error {
			if err := healthServer.Serve(ls.health); !errors.Is(err, http.ErrServerClosed) {
				return fmt.Errorf("serve health: %w", err)
			}
			return nil
		})
	}
	g.Go(func() error {
		<-gctx.Done()
		defer stopAfterServers()
		if healthServer != nil {
			defer func() { _ = healthServer.Close() }()
		}
		probes.draining.Store(true)
		if cfg.drainDelay > 0 {
			logger.Info("draining", "delay", cfg.drainDelay.String())
			delay := time.NewTimer(cfg.drainDelay)
			<-delay.C
		}
		logger.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(gctx), shutdownGrace)
		defer cancel()
		endChanges()
		hosts.Shutdown()
		edges.Shutdown()
		if ls.tcp != nil {
			_ = ls.tcp.Close()
		}
		var finishing sync.WaitGroup
		for _, server := range []*http.Server{httpServer, edgeServer} {
			finishing.Go(func() {
				if err := server.Shutdown(shutdownCtx); err != nil {
					_ = server.Close()
				}
			})
		}
		for _, server := range []*grpc.Server{grpcServer, relayServer} {
			finishing.Go(func() { finish(shutdownCtx, server.GracefulStop, server.Stop) })
		}
		finishing.Go(func() { finish(shutdownCtx, func() { <-tcpServed }, endTCP) })
		finishing.Wait()
		// Shutdown does not wait for upgraded connections, such as
		// WebSockets.
		finish(shutdownCtx, openRequests.Wait, func() {})
		return nil
	})
	err = g.Wait()
	hosts.Wait()
	if err != nil {
		return fmt.Errorf("serve: %w", err)
	}
	return nil
}

// finish waits for wait to return, and ends what it waits for with ctx.
func finish(ctx context.Context, wait, end func()) {
	done := make(chan struct{})
	go func() { wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		end()
	}
}

// counted counts the requests handler serves, upgraded ones included.
func counted(open *sync.WaitGroup, handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		open.Add(1)
		defer open.Done()
		handler.ServeHTTP(w, r)
	})
}
