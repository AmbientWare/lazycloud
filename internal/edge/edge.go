package edge

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"

	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

type Config struct {
	// URL is the public base URL workloads answer under, such as
	// https://lazycloud.run.
	URL string
	// Domains registers customer hostnames; nil leaves custom domains
	// unavailable.
	Domains Provider
	// RelayAddress is where other servers' edges reach this one's
	// EdgeRelay service.
	RelayAddress string
	// TCPURL is the tls://host:port TCP pods answer under; empty serves
	// none.
	TCPURL string
	// SessionPool holds the route listener's LISTEN connection
	// (database.OpenMigrated).
	SessionPool *pgxpool.Pool
	// FailureCheckInterval bounds how often waiting requests of one
	// release ask whether it can start; FailureCheckInterval in production.
	FailureCheckInterval time.Duration
	// RequestFlush bounds how long a request record waits to be written
	// with others; RequestFlush in production.
	RequestFlush time.Duration
	// MissReloadInterval is the least time between route reloads that
	// hosts missing from the route table start; MissReloadInterval in
	// production.
	MissReloadInterval time.Duration
	// PodTicketKey signs the tickets of pod connections between hosts.
	PodTicketKey ed25519.PrivateKey
}

// FailureCheckInterval is Config.FailureCheckInterval in production.
const FailureCheckInterval = time.Second

// RequestFlush is Config.RequestFlush in production.
const RequestFlush = time.Second

// MissReloadInterval is Config.MissReloadInterval in production.
const MissReloadInterval = 250 * time.Millisecond

func (c Config) validate() error {
	if c.FailureCheckInterval <= 0 {
		return fmt.Errorf("edge: the failure check interval must be positive, not %s", c.FailureCheckInterval)
	}
	if c.RequestFlush <= 0 {
		return fmt.Errorf("edge: the request flush must be positive, not %s", c.RequestFlush)
	}
	if c.MissReloadInterval <= 0 {
		return fmt.Errorf("edge: the miss reload interval must be positive, not %s", c.MissReloadInterval)
	}
	if len(c.PodTicketKey) != ed25519.PrivateKeySize {
		return errors.New("edge: the pod ticket key must be an Ed25519 private key")
	}
	return nil
}

// Edge routes workload traffic. One edge runs in each server process; each
// publishes its own demand under its own id.
type Edge struct {
	id           uuid.UUID
	pool         *pgxpool.Pool
	session      *pgxpool.Pool
	queries      *Queries
	identity     *identity.Identity
	execution    *execution.Execution
	listener     *database.Listener
	urls         URLs
	domains      Provider
	logger       *slog.Logger
	failureCheck time.Duration
	requestFlush time.Duration
	missReload   time.Duration

	routes atomic.Pointer[routeTable]
	// reloading serializes route reloads and guards reloadStarted.
	reloading      sync.Mutex
	reloadStarted  time.Time
	auth           authCache
	hosts          hostStreams
	bodies         bodyBudget
	relay          *relaying
	tcp            TCPAddress
	tcpTargets     tcpTargets
	flows          egressFlows
	podTicketKey   ed25519.PrivateKey
	podRelays      hostproto.Shares[identity.WorkspaceID]
	podWaits       podWaits
	holds          containerHolds
	records        chan requestRecord
	droppedRecords atomic.Int64

	// mu guards releases, versions, workloads, loads, elsewhere and misses,
	// and is held only for map and counter updates, never across I/O.
	mu        sync.Mutex
	releases  map[uuid.UUID]*release
	versions  map[versionKey]uuid.UUID
	workloads map[uuid.UUID]*workloadState
	loads     map[uuid.UUID]*releaseLoad
	// elsewhere is the requests waiting at the other edges, by release, as
	// they last published them.
	elsewhere map[uuid.UUID]int
	misses    map[uuid.UUID]time.Time
	refresh   chan uuid.UUID
	publish   chan struct{}
}

type versionKey struct {
	workload uuid.UUID
	version  int32
}

// NewEdge returns the edge. listener must listen on database.ChannelTask
// for function invocations.
func NewEdge(pool *pgxpool.Pool, id *identity.Identity, exec *execution.Execution, listener *database.Listener, cfg Config, logger *slog.Logger) (*Edge, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	urls, err := ParseURLs(cfg.URL)
	if err != nil {
		return nil, err
	}
	e := &Edge{
		id: uuid.New(), pool: pool, session: cfg.SessionPool, queries: New(pool), identity: id, execution: exec, listener: listener,
		urls: urls, domains: cfg.Domains, logger: logger, failureCheck: cfg.FailureCheckInterval, requestFlush: cfg.RequestFlush, missReload: cfg.MissReloadInterval,
		releases:     map[uuid.UUID]*release{},
		versions:     map[versionKey]uuid.UUID{},
		workloads:    map[uuid.UUID]*workloadState{},
		loads:        map[uuid.UUID]*releaseLoad{},
		misses:       map[uuid.UUID]time.Time{},
		refresh:      make(chan uuid.UUID, refreshQueue),
		publish:      make(chan struct{}, 1),
		records:      make(chan requestRecord, requestQueue),
		podTicketKey: cfg.PodTicketKey,
	}
	e.auth.entries = map[authKey]time.Time{}
	e.holds.first = make(chan struct{}, 1)
	if cfg.TCPURL != "" {
		if e.tcp, err = ParseTCPAddress(cfg.TCPURL); err != nil {
			return nil, err
		}
	}
	relay, err := newRelaying(cfg.RelayAddress)
	if err != nil {
		return nil, err
	}
	e.relay = relay
	e.hosts.hosts = map[uuid.UUID]*hostPool{}
	e.hosts.shut = make(chan struct{})
	e.routes.Store(&routeTable{
		bySubdomain: map[string]*workload{}, byHostname: map[string]*workload{}, byID: map[uuid.UUID]*workload{},
	})
	return e, nil
}

const refreshQueue = 1024

// Run keeps the route table and container sets current from NOTIFY, and
// publishes demand, until ctx ends.
func (e *Edge) Run(ctx context.Context) error {
	if err := e.registerOnce(ctx); err != nil {
		return err
	}
	routes, err := e.loadRoutes(ctx)
	if err != nil {
		return err
	}
	e.routes.Store(routes)
	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error { return e.watch(ctx) })
	g.Go(func() error { e.refreshContainers(ctx); return nil })
	g.Go(func() error { e.publishLoads(ctx); return nil })
	g.Go(func() error { e.reconcileDomains(ctx); return nil })
	g.Go(func() error { e.writeRequests(ctx); return nil })
	g.Go(func() error { e.register(ctx); return nil })
	g.Go(func() error { e.renewHolds(ctx); return nil })
	if err := g.Wait(); err != nil && !errors.Is(err, context.Canceled) {
		return fmt.Errorf("edge: %w", err)
	}
	return nil
}
