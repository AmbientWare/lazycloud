// Package databases owns managed databases: the databases table, what a
// database is made of, its backups and the status a user sees. A database is
// a row here, a workload in the system app that runs its engine, two
// workspace secrets and, when durable, one block volume. Its name is a pod
// alias that routes to the workload of its primary node; a replica is a
// second row that names the database's row and has a workload and a volume
// of its own. A public database has its aliases published on the TCP edge
// and their URLs in secrets of their own. Control owns the release,
// execution the container and the alias, compute the host, storage the
// volume and its snapshots, secrets the credentials, edge the public host
// names and billing the admission; this package composes them and writes
// none of their tables.
package databases

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/control"
	"github.com/AmbientWare/lazycloud/internal/cpu"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/edge"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/secrets"
	"github.com/AmbientWare/lazycloud/internal/storage"
)

// Channel's payload is always a database id.
const Channel = database.ChannelDatabase

type ID uuid.UUID

func (id ID) String() string { return uuid.UUID(id).String() }

type Mode string

const (
	ModeDurable Mode = "durable"
	ModeCache   Mode = "cache"
)

var (
	ErrNotFound           error = &apitypes.Error{Code: apitypes.NotFound, Message: "database not found"}
	ErrUnsupported        error = &apitypes.Error{Code: apitypes.Unsupported, Message: "this server has no cloud fleet to run databases on"}
	ErrNoVolumeCapability error = &apitypes.Error{
		Code:    apitypes.Unsupported,
		Message: "the connected AWS account does not let LazyCloud keep database volumes; update its connection to add them",
	}
	ErrVolumeLost error = &apitypes.Error{
		Code:    apitypes.Conflict,
		Message: "the database's volume no longer exists; restore a backup into a new database",
	}
)

var namePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

type Config struct {
	MinVolumeGiB, MaxVolumeGiB int32
	// DefaultVolumeGiB is the volume of a durable database created without
	// one.
	DefaultVolumeGiB             int32
	VolumeIOPS, VolumeThroughput int32
	BackupEvery, BackupRetry     time.Duration
	// SyncLagBytes is how far behind a streaming Postgres standby may be
	// when its primary is asked to require it for every commit.
	SyncLagBytes int64
	// Public is where the TCP edge answers; nil on a server that runs none.
	Public *edge.TCPAddress
}

// DefaultConfig provisions volumes at the gp3 baseline, which costs nothing
// beyond the volume's size.
func DefaultConfig() Config {
	return Config{
		MinVolumeGiB: 10, MaxVolumeGiB: 16384, DefaultVolumeGiB: 20, VolumeIOPS: 3000, VolumeThroughput: 125,
		BackupEvery: 24 * time.Hour, BackupRetry: time.Hour, SyncLagBytes: 16 << 20,
	}
}

type Databases struct {
	pool      *pgxpool.Pool
	queries   *Queries
	config    Config
	storage   *storage.Storage
	compute   *compute.Compute
	execution *execution.Execution
	secrets   *secrets.Secrets
}

func NewDatabases(pool *pgxpool.Pool, store *storage.Storage, comp *compute.Compute, exec *execution.Execution, vault *secrets.Secrets, config Config) *Databases {
	return &Databases{pool: pool, queries: New(pool), config: config, storage: store, compute: comp, execution: exec, secrets: vault}
}

type Volume struct {
	SizeGiB   int
	TargetGiB int
}

type Database struct {
	ID           ID
	Workspace    identity.WorkspaceID
	Name         string
	Engine       apitypes.DatabaseEngine
	MajorVersion int
	Mode         Mode
	Size         string
	Host         string
	Port         int
	CPUMillis    cpu.Millis
	MemoryBytes  int64
	Volume       *Volume
	Workload     control.WorkloadID
	Container    *execution.ContainerID
	Status       Status
	RestoredFrom *uuid.UUID
	CreatedAt    time.Time
	Replicas     int
	ReplicaZone  ReplicaZone
	ReadHost     *string
	Primary      ID
	// SyncState is nil for Valkey, whose replication is asynchronous.
	SyncState    *SyncState
	ClusterEpoch int64
	Public       bool
	// The public hosts and port are nil on a server that runs no TCP edge,
	// such as the scheduler.
	PublicHost, PublicReadHost *string
	PublicPort                 *int
}

type Page struct {
	Databases  []Database
	NextCursor *string
}

type CreateRequest struct {
	Name   string
	Engine apitypes.DatabaseEngine
	Size   string
	Mode   Mode
	// VolumeGiB is nil for Config.DefaultVolumeGiB, and for a cache.
	VolumeGiB *int32
	Replicas  int
	// ReplicaZone is where a replica goes; nil is ReplicaZoneSame.
	ReplicaZone *ReplicaZone
	Public      bool
}

type RestoreRequest struct {
	Backup      uuid.UUID
	Name        string
	Size        string
	VolumeGiB   int32
	Replicas    int
	ReplicaZone *ReplicaZone
	Public      bool
}

type UpdateRequest struct {
	Size      *string
	VolumeGiB *int32
	Replicas  *int
	// ReplicaZone is where a replica this update adds goes; nil is
	// ReplicaZoneSame. A replica's zone is fixed once it exists.
	ReplicaZone *ReplicaZone
	Public      *bool
}

type Deleted struct {
	FinalBackup *uuid.UUID
	KeptBackup  *uuid.UUID
}

type plan struct {
	name      string
	engine    engine
	size      compute.DatabaseSize
	durable   bool
	volumeGiB int32
	restore   *uuid.UUID
	replicas  int
	zone      *ReplicaZone
	public    bool
}

const MaxReplicas = 1

func checkReplicas(replicas int) error {
	if replicas < 0 || replicas > MaxReplicas {
		return apitypes.Invalid("a database has at most %d replica", MaxReplicas)
	}
	return nil
}

func nameTaken(name string) error {
	return &apitypes.Error{Code: apitypes.Conflict, Message: "a database named " + name + " exists in this workspace"}
}

func sizeNamed(name string) (compute.DatabaseSize, error) {
	size, ok := compute.DatabaseSizeNamed(name)
	if !ok {
		return compute.DatabaseSize{}, apitypes.Invalid("unknown database size %q", name)
	}
	return size, nil
}

func (d *Databases) checkVolume(gib int32) error {
	if gib < d.config.MinVolumeGiB || gib > d.config.MaxVolumeGiB {
		return apitypes.Invalid("a database volume is between %d and %d GiB", d.config.MinVolumeGiB, d.config.MaxVolumeGiB)
	}
	return nil
}

func (d *Databases) Create(ctx context.Context, workspace identity.WorkspaceID, req CreateRequest) (Database, error) {
	e, err := engineOf(req.Engine)
	if err != nil {
		return Database{}, err
	}
	size, err := sizeNamed(req.Size)
	if err != nil {
		return Database{}, err
	}
	p := plan{
		name: req.Name, engine: e, size: size, durable: req.Mode == ModeDurable,
		replicas: req.Replicas, zone: req.ReplicaZone, public: req.Public,
	}
	switch {
	case req.Mode != ModeDurable && req.Mode != ModeCache:
		return Database{}, apitypes.Invalid("unknown database mode %q", req.Mode)
	case !p.durable && e.name != apitypes.Valkey:
		return Database{}, apitypes.Invalid("only Valkey runs as a cache; a %s database is durable", e.name)
	case !p.durable && req.VolumeGiB != nil:
		return Database{}, apitypes.Invalid("a cache keeps no data and has no volume")
	}
	if p.durable {
		p.volumeGiB = d.config.DefaultVolumeGiB
		if req.VolumeGiB != nil {
			p.volumeGiB = *req.VolumeGiB
		}
		if err := d.checkVolume(p.volumeGiB); err != nil {
			return Database{}, err
		}
	}
	return d.create(ctx, workspace, p)
}

func (d *Databases) Restore(ctx context.Context, workspace identity.WorkspaceID, req RestoreRequest) (Database, error) {
	backup, err := d.storage.GetBlockVolumeSnapshot(ctx, workspace, req.Backup)
	if err != nil {
		return Database{}, fmt.Errorf("read backup: %w", err)
	}
	e, err := engineAt(apitypes.DatabaseEngine(backup.Engine), backup.MajorVersion)
	if errors.Is(err, ErrNoEngineImage) {
		return Database{}, &apitypes.Error{Code: apitypes.Unsupported, Message: fmt.Sprintf(
			"the backup is of %s %d, which the platform no longer runs", backup.Engine, backup.MajorVersion)}
	}
	if err != nil {
		return Database{}, err
	}
	size, err := sizeNamed(req.Size)
	if err != nil {
		return Database{}, err
	}
	if backup.State != storage.BlockVolumeSnapshotReady || backup.Bytes == nil {
		return Database{}, &apitypes.Error{Code: apitypes.Conflict, Message: "the backup is not ready to restore from"}
	}
	const gib = 1 << 30
	volume := max(int64(req.VolumeGiB), (*backup.Bytes+gib-1)/gib)
	if volume > int64(d.config.MaxVolumeGiB) {
		return Database{}, apitypes.Invalid("a database volume is at most %d GiB", d.config.MaxVolumeGiB)
	}
	return d.create(ctx, workspace, plan{
		name: req.Name, engine: e, size: size, durable: true, volumeGiB: arith.ClampInt32(volume), restore: &req.Backup,
		replicas: req.Replicas, zone: req.ReplicaZone, public: req.Public,
	})
}

func (d *Databases) supported(ctx context.Context, workspace identity.WorkspaceID) error {
	if !d.storage.BlockVolumesSupported() {
		return ErrUnsupported
	}
	connection, err := d.queries.WorkspaceConnection(ctx, uuid.UUID(workspace))
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("read workspace connection: %w", err)
	}
	if connection == nil {
		return nil
	}
	account, err := d.compute.ConnectedAccount(ctx, *connection)
	if err != nil {
		return fmt.Errorf("read connected account: %w", err)
	}
	if !account.Can(compute.CapabilityBlockVolumes) {
		return ErrNoVolumeCapability
	}
	return nil
}

func (d *Databases) create(ctx context.Context, workspace identity.WorkspaceID, p plan) (Database, error) {
	if !namePattern.MatchString(p.name) {
		return Database{}, apitypes.Invalid("a database name is 1 to 63 lower-case letters, digits and hyphens, and starts and ends with a letter or digit")
	}
	if strings.HasSuffix(p.name, readAliasSuffix) {
		return Database{}, apitypes.Invalid("a database name cannot end in %s, which names a database's read address", readAliasSuffix)
	}
	if strings.HasSuffix(p.name, publicSuffix) {
		return Database{}, apitypes.Invalid("a database name cannot end in %s, which names the secret of a database's public address", publicSuffix)
	}
	if err := checkReplicas(p.replicas); err != nil {
		return Database{}, err
	}
	zone, err := replicaZone(p.zone)
	if err != nil {
		return Database{}, err
	}
	if p.replicas > 0 && len(p.name) > maxReplicatedName {
		return Database{}, ErrNameTooLongForReplica
	}
	if err := d.supported(ctx, workspace); err != nil {
		return Database{}, err
	}
	password := rand.Text()
	host, err := hostOf(p.name)
	if err != nil {
		return Database{}, err
	}
	url := p.engine.url(host, password)
	var id uuid.UUID
	err = pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		q := d.queries.WithTx(tx)
		if _, err := q.LiveDatabaseNamed(ctx, LiveDatabaseNamedParams{WorkspaceID: uuid.UUID(workspace), Name: p.name}); err == nil {
			return nameTaken(p.name)
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read database name: %w", err)
		}
		if err := billing.AdmitDatabase(ctx, tx, billing.DatabaseRequest{
			Workspace: uuid.UUID(workspace), VolumeGiB: int64(p.volumeGiB) * int64(1+p.replicas),
		}); err != nil {
			return err
		}
		mode, volume := ModeCache, (*uuid.UUID)(nil)
		if p.durable {
			created, err := d.storage.CreateBlockVolume(ctx, tx, workspace, storage.BlockVolumeSpec{
				SizeGiB: p.volumeGiB, IOPS: d.config.VolumeIOPS, Throughput: d.config.VolumeThroughput, RestoreFrom: p.restore,
			})
			if err != nil {
				return err
			}
			mode, volume = ModeDurable, &created
		}
		if err := d.secrets.SetDatabaseSecret(ctx, tx, workspace, PasswordSecret(p.name), password); err != nil {
			return err
		}
		if err := d.secrets.SetDatabaseSecret(ctx, tx, workspace, URLSecret(p.name), url); err != nil {
			return err
		}
		release, err := control.DeployDatabase(ctx, tx, workspace, p.engine.spec(p.name, p.name, p.size, p.durable))
		if err != nil {
			return err
		}
		id, err = q.InsertDatabase(ctx, InsertDatabaseParams{
			WorkspaceID: uuid.UUID(workspace), Name: p.name, WorkloadID: uuid.UUID(release.Workload), BlockVolumeID: volume,
			Engine: string(p.engine.name), MajorVersion: p.engine.major, Mode: string(mode), RestoredFrom: p.restore,
			SyncState: (*string)(aloneSync(p.engine.name)),
		})
		if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && database.IsUniqueViolation(err) && pgErr.TableName == "databases" {
			return nameTaken(p.name)
		}
		if err != nil {
			return fmt.Errorf("insert database: %w", err)
		}
		if err := execution.AllocatePodAlias(ctx, tx, workspace, p.name, uuid.UUID(release.Workload)); err != nil {
			return err
		}
		if p.replicas > 0 {
			err := d.addReplica(ctx, tx, q, workspace, replica{
				root: id, name: p.name, engine: p.engine, size: p.size, durable: p.durable, volumeGiB: p.volumeGiB, zone: zone,
				primaryWorkload: uuid.UUID(release.Workload), primaryWorkloadName: p.name, password: password,
			})
			if err != nil {
				return err
			}
		}
		if p.public {
			if err := d.setPublic(ctx, tx, q, workspace, p.name, p.engine, password, true, p.replicas); err != nil {
				return err
			}
		}
		return database.Notify(ctx, tx, Channel, id.String())
	})
	if err != nil {
		return Database{}, fmt.Errorf("create database %s: %w", p.name, err)
	}
	return d.Get(ctx, workspace, ID(id))
}

type facts struct {
	root, primary          DatabaseFact
	resizeTo               *string
	publicID, publicReadID *uuid.UUID
}

func (d *Databases) Get(ctx context.Context, workspace identity.WorkspaceID, id ID) (Database, error) {
	row, err := d.queries.DatabaseFacts(ctx, DatabaseFactsParams{WorkspaceID: uuid.UUID(workspace), ID: uuid.UUID(id)})
	if errors.Is(err, pgx.ErrNoRows) {
		return Database{}, ErrNotFound
	}
	if err != nil {
		return Database{}, fmt.Errorf("read database: %w", err)
	}
	views, err := d.views(ctx, []facts{{
		root: row.DatabaseFact, primary: row.DatabaseFact_2, resizeTo: row.ResizeTo, publicID: row.PublicID, publicReadID: row.PublicReadID,
	}})
	if err != nil {
		return Database{}, err
	}
	return views[0], nil
}

// List pages the workspace's databases by name; a non-nil name keeps only
// the database of exactly that name.
func (d *Databases) List(ctx context.Context, workspace identity.WorkspaceID, name *string, cursor string, limit int) (Page, error) {
	var after string
	if err := apitypes.DecodeCursor(cursor, &after); err != nil {
		return Page{}, err
	}
	size := database.PageSize[int32](limit)
	rows, err := d.queries.WorkspaceDatabaseFacts(ctx, WorkspaceDatabaseFactsParams{WorkspaceID: uuid.UUID(workspace), Name: name, AfterName: after, MaxRows: size + 1})
	if err != nil {
		return Page{}, fmt.Errorf("list databases: %w", err)
	}
	rows, more := database.Page(rows, size)
	all := make([]facts, len(rows))
	for n, row := range rows {
		all[n] = facts{
			root: row.DatabaseFact, primary: row.DatabaseFact_2, resizeTo: row.ResizeTo, publicID: row.PublicID, publicReadID: row.PublicReadID,
		}
	}
	page := Page{}
	if page.Databases, err = d.views(ctx, all); err != nil {
		return Page{}, err
	}
	if more {
		page.NextCursor = new(apitypes.EncodeCursor(all[len(all)-1].root.Name))
	}
	return page, nil
}

func (d *Databases) views(ctx context.Context, all []facts) ([]Database, error) {
	primaries := make([]DatabaseFact, len(all))
	for n, f := range all {
		primaries[n] = f.primary
	}
	statuses, err := d.statuses(ctx, primaries)
	if err != nil {
		return nil, err
	}
	out := make([]Database, len(all))
	for n, f := range all {
		if out[n], err = d.view(f, statuses[n]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (d *Databases) view(f facts, status Status) (Database, error) {
	root, primary := f.root, f.primary
	e, err := engineOf(apitypes.DatabaseEngine(root.Engine))
	if err != nil {
		return Database{}, err
	}
	host, err := hostOf(root.Name)
	if err != nil {
		return Database{}, err
	}
	out := Database{
		Replicas: int(root.Replicas), ReplicaZone: ReplicaZone(root.ReplicaZone), Primary: ID(primary.ID),
		SyncState: (*SyncState)(root.SyncState), ClusterEpoch: root.ClusterEpoch,
		ID: ID(root.ID), Workspace: identity.WorkspaceID(root.WorkspaceID), Name: root.Name, Engine: e.name, Host: host, Port: e.port,
		MajorVersion: int(root.MajorVersion), Mode: Mode(root.Mode), Size: primary.Size, Workload: control.WorkloadID(primary.WorkloadID),
		Container: (*execution.ContainerID)(primary.ContainerID), Status: status, RestoredFrom: root.RestoredFrom, CreatedAt: root.CreatedAt,
	}
	if f.resizeTo != nil {
		out.Size = *f.resizeTo
	}
	if root.Replicas > 0 {
		read, err := hostOf(root.Name + readAliasSuffix)
		if err != nil {
			return Database{}, err
		}
		out.ReadHost = &read
	}
	out.Public = f.publicID != nil
	if address, port, err := d.tcpEdge(); out.Public && err == nil {
		out.PublicHost, out.PublicPort = new(address.Host(*f.publicID, e.port)), &port
		if f.publicReadID != nil {
			out.PublicReadHost = new(address.Host(*f.publicReadID, e.port))
		}
	}
	if size, ok := compute.DatabaseSizeNamed(out.Size); ok {
		out.CPUMillis, out.MemoryBytes = size.CPUMillis, size.InstanceMemoryBytes
	}
	if primary.BlockVolumeID != nil {
		out.Volume = &Volume{SizeGiB: int(primary.VolumeGib), TargetGiB: int(primary.VolumeTargetGib)}
	}
	return out, nil
}

// change runs one change to a database under its row lock, so changes to
// one database happen one at a time and each sees the last one's result.
func (d *Databases) change(ctx context.Context, workspace identity.WorkspaceID, id ID, what string,
	do func(tx pgx.Tx, q *Queries, row LockDatabaseRow) error,
) error {
	err := pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		q := d.queries.WithTx(tx)
		row, err := q.LockDatabase(ctx, LockDatabaseParams{WorkspaceID: uuid.UUID(workspace), ID: uuid.UUID(id)})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("lock database: %w", err)
		}
		if err := do(tx, q, row); err != nil {
			return err
		}
		return database.Notify(ctx, tx, Channel, row.ID.String())
	})
	if err != nil {
		return fmt.Errorf("%s database %s: %w", what, id, err)
	}
	return nil
}

// Update's transaction keeps the nodes' sizes, volumes and number from
// changing unless billing admits the result, and leaves a stopped database
// stopped.
func (d *Databases) Update(ctx context.Context, workspace identity.WorkspaceID, id ID, req UpdateRequest) (Database, error) {
	if req.Replicas != nil {
		if err := checkReplicas(*req.Replicas); err != nil {
			return Database{}, err
		}
	}
	// The password is read before the transaction, which never waits for a
	// second connection of the pool it holds one of.
	password := ""
	if req.Replicas != nil && *req.Replicas > 0 || req.Public != nil && *req.Public {
		current, err := d.Get(ctx, workspace, id)
		if err != nil {
			return Database{}, err
		}
		if _, password, err = d.secrets.Reveal(ctx, workspace, PasswordSecret(current.Name)); err != nil {
			return Database{}, fmt.Errorf("read the password of database %s: %w", id, err)
		}
	}
	err := d.change(ctx, workspace, id, "update", func(tx pgx.Tx, q *Queries, row LockDatabaseRow) error {
		c, err := d.cluster(ctx, q, row)
		if err != nil {
			return err
		}
		reread := func() error {
			if row, err = q.LockDatabase(ctx, LockDatabaseParams{WorkspaceID: row.WorkspaceID, ID: row.ID}); err != nil {
				return fmt.Errorf("lock database: %w", err)
			}
			c, err = d.cluster(ctx, q, row)
			return err
		}
		if storage.BlockVolumeState(c.primary.VolumeState) == storage.BlockVolumeLost {
			return ErrVolumeLost
		}
		running := c.primary.Size
		if row.ResizeTo != nil {
			running = *row.ResizeTo
		}
		size, err := sizeNamed(running)
		if err != nil {
			return err
		}
		resize := req.Size != nil && *req.Size != running
		if resize {
			if size, err = sizeNamed(*req.Size); err != nil {
				return err
			}
		}
		volume := c.primary.VolumeTargetGib
		grow := req.VolumeGiB != nil && *req.VolumeGiB != volume
		if grow {
			switch {
			case c.primary.BlockVolumeID == nil:
				return apitypes.Invalid("a cache keeps no data and has no volume")
			case *req.VolumeGiB < volume:
				return apitypes.Invalid("a database volume only grows; it is %d GiB", volume)
			}
			if err := d.checkVolume(*req.VolumeGiB); err != nil {
				return err
			}
			volume = *req.VolumeGiB
		}
		replicas := int(row.Replicas)
		if req.Replicas != nil {
			replicas = *req.Replicas
		}
		add, drop := replicas > int(row.Replicas), replicas < int(row.Replicas)
		zone := ReplicaZone(row.ReplicaZone)
		if req.ReplicaZone != nil {
			asked, err := replicaZone(req.ReplicaZone)
			if err != nil {
				return err
			}
			if !add && asked != zone {
				return apitypes.Invalid("a replica's zone is chosen when the replica is added")
			}
			zone = asked
		} else if add {
			zone = ReplicaZoneSame
		}
		if req.Public != nil {
			e, err := engineNamed(apitypes.DatabaseEngine(row.Engine))
			if err != nil {
				return err
			}
			if err := d.setPublic(ctx, tx, q, workspace, row.Name, e, password, *req.Public, min(replicas, int(row.Replicas))); err != nil {
				return err
			}
		}
		if !resize && !grow && !add && !drop {
			return nil
		}
		admit := billing.DatabaseRequest{Workspace: row.WorkspaceID, Database: &row.ID}
		if c.primary.BlockVolumeID != nil && (grow || add) {
			admit.VolumeGiB = int64(volume) * int64(1+replicas)
		}
		if err := billing.AdmitDatabase(ctx, tx, admit); err != nil {
			return err
		}
		if drop {
			if err := d.removeReplica(ctx, tx, q, c); err != nil {
				return err
			}
			if err := reread(); err != nil {
				return err
			}
		}
		if grow {
			for _, n := range c.nodes() {
				if err := d.storage.GrowBlockVolume(ctx, tx, *n.BlockVolumeID, volume); err != nil {
					return err
				}
			}
		}
		if add {
			e, err := engineAt(apitypes.DatabaseEngine(row.Engine), row.MajorVersion)
			if errors.Is(err, ErrNoEngineImage) {
				return &apitypes.Error{Code: apitypes.Unsupported, Message: engineGone(row.Engine, row.MajorVersion)}
			}
			if err != nil {
				return err
			}
			err = d.addReplica(ctx, tx, q, workspace, replica{
				root: row.ID, name: row.Name, engine: e, size: size, durable: Mode(row.Mode) == ModeDurable, volumeGiB: volume, zone: zone,
				primaryWorkload: c.primary.WorkloadID, primaryWorkloadName: c.primary.WorkloadName, password: password,
			})
			if err != nil {
				return err
			}
			if err := reread(); err != nil {
				return err
			}
			if _, err := d.placeReplica(ctx, tx, q, c); err != nil {
				return err
			}
			if err := reread(); err != nil {
				return err
			}
		}
		if !resize {
			return nil
		}
		if c.standby != nil && c.primary.active() {
			if err := q.SetResize(ctx, SetResizeParams{ID: row.ID, ResizeTo: req.Size}); err != nil {
				return fmt.Errorf("record the resize: %w", err)
			}
			if err := reread(); err != nil {
				return err
			}
			_, err := d.resize(ctx, tx, q, c)
			return err
		}
		for _, n := range c.nodes() {
			if err := d.deployNode(ctx, tx, c, n, size); err != nil {
				return err
			}
		}
		if err := q.SetResize(ctx, SetResizeParams{ID: row.ID}); err != nil {
			return fmt.Errorf("end the resize: %w", err)
		}
		return nil
	})
	if err != nil {
		return Database{}, err
	}
	return d.Get(ctx, workspace, id)
}

// Start runs a stopped database again, primary first, and is the way back
// for one that stopped starting after failed starts: execution gives it one
// more start. A replica with no place yet starts when it gets one.
func (d *Databases) Start(ctx context.Context, workspace identity.WorkspaceID, id ID) (Database, error) {
	err := d.change(ctx, workspace, id, "start", func(tx pgx.Tx, q *Queries, row LockDatabaseRow) error {
		c, err := d.cluster(ctx, q, row)
		if err != nil {
			return err
		}
		if storage.BlockVolumeState(c.primary.VolumeState) == storage.BlockVolumeLost {
			return ErrVolumeLost
		}
		if err := billing.AdmitDatabase(ctx, tx, billing.DatabaseRequest{Workspace: row.WorkspaceID, Database: &row.ID}); err != nil {
			return err
		}
		for _, n := range c.nodes() {
			if n.Replica && !n.Placed {
				continue
			}
			if err := control.SetDatabaseWorkload(ctx, tx, workspace, control.WorkloadID(n.WorkloadID), control.WorkloadActive); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return Database{}, err
	}
	return d.Get(ctx, workspace, id)
}

// Stop's transaction leaves the database committing alone, so the
// primary's last commits wait for no stopped standby and the standby is
// promoted only after it has caught up again.
func (d *Databases) Stop(ctx context.Context, workspace identity.WorkspaceID, id ID) (Database, error) {
	err := d.change(ctx, workspace, id, "stop", func(tx pgx.Tx, q *Queries, row LockDatabaseRow) error {
		c, err := d.cluster(ctx, q, row)
		if err != nil {
			return err
		}
		if c.sync() {
			if err := commitSync(ctx, q, row, SyncSolo); err != nil {
				return err
			}
		}
		for _, n := range slices.Backward(c.nodes()) {
			if err := control.SetDatabaseWorkload(ctx, tx, workspace, control.WorkloadID(n.WorkloadID), control.WorkloadStopped); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return Database{}, err
	}
	return d.Get(ctx, workspace, id)
}

func (d *Databases) Delete(ctx context.Context, workspace identity.WorkspaceID, id ID, finalBackup bool) (Deleted, error) {
	var out Deleted
	err := d.change(ctx, workspace, id, "delete", func(tx pgx.Tx, q *Queries, row LockDatabaseRow) error {
		var err error
		out, err = d.remove(ctx, tx, q, row, finalBackup)
		return err
	})
	return out, err
}

// remove holds two invariants in the caller's transaction. Once a database
// is marked deleted every node's workload is deleted, its secrets are gone
// and every node's volume is asked to go, so nothing of it keeps running or
// billing by accident. And a delete that asks for a final backup, which is
// of the primary's volume, never leaves the database without one: its
// earlier backups go only when storage finishes the final one, and the
// latest stays when storage cannot take it.
func (d *Databases) remove(ctx context.Context, tx pgx.Tx, q *Queries, row LockDatabaseRow, finalBackup bool) (Deleted, error) {
	var out Deleted
	workspace := identity.WorkspaceID(row.WorkspaceID)
	c, err := d.cluster(ctx, q, row)
	if err != nil {
		return Deleted{}, err
	}
	for _, n := range c.nodes() {
		if err := q.MarkDatabaseDeleted(ctx, n.ID); err != nil {
			return Deleted{}, fmt.Errorf("mark database deleted: %w", err)
		}
	}
	if err := q.DeleteNodeReports(ctx, row.ID); err != nil {
		return Deleted{}, fmt.Errorf("delete the database's node reports: %w", err)
	}
	if c.primary.BlockVolumeID != nil {
		if !finalBackup {
			if err := d.storage.ExpireDatabaseBackups(ctx, tx, row.ID); err != nil {
				return Deleted{}, err
			}
		} else {
			backup, err := d.storage.RequestBlockVolumeSnapshot(ctx, tx, storage.BlockVolumeSnapshotRequest{
				Volume: *c.primary.BlockVolumeID, Kind: storage.BlockVolumeSnapshotFinal,
			})
			switch {
			case errors.Is(err, storage.ErrBlockVolumeNotSnapshottable):
				if out.KeptBackup, err = d.storage.KeepLatestDatabaseBackup(ctx, tx, row.ID); err != nil {
					return Deleted{}, err
				}
			case err != nil:
				return Deleted{}, err
			default:
				out.FinalBackup = &backup
			}
		}
	}
	for _, n := range c.nodes() {
		if n.BlockVolumeID != nil {
			if err := d.storage.DeleteBlockVolume(ctx, tx, *n.BlockVolumeID); err != nil {
				return Deleted{}, err
			}
		}
	}
	held := []string{PasswordSecret(row.Name), URLSecret(row.Name)}
	if row.Replicas > 0 {
		held = append(held, ReadURLSecret(row.Name))
	}
	for _, name := range held {
		if err := d.deleteSecret(ctx, tx, workspace, name); err != nil {
			return Deleted{}, err
		}
	}
	primary, read := outsides(row.Name)
	for _, a := range []outside{primary, read} {
		if err := d.closePublic(ctx, tx, workspace, a); err != nil {
			return Deleted{}, err
		}
	}
	for _, n := range c.nodes() {
		err := control.SetDatabaseWorkload(ctx, tx, workspace, control.WorkloadID(n.WorkloadID), control.WorkloadDeleted)
		if err != nil && !errors.Is(err, control.ErrNotFound) {
			return Deleted{}, err
		}
	}
	return out, nil
}

func (d *Databases) deleteSecret(ctx context.Context, tx pgx.Tx, workspace identity.WorkspaceID, name string) error {
	err := d.secrets.DeleteDatabaseSecret(ctx, tx, workspace, name)
	if _, gone := errors.AsType[*secrets.NotFoundError](err); err != nil && !gone {
		return err
	}
	return nil
}

// DeleteWorkspaceDatabases runs before storage deletes a deleted
// workspace's block volumes, which storage keeps while a database is live.
func (d *Databases) DeleteWorkspaceDatabases(ctx context.Context, workspace identity.WorkspaceID) (int, error) {
	return d.removeAll(ctx, workspace, false)
}

// DeleteUnfundedDatabases deletes the workspace's databases at the end of
// its owner's unfunded period. A workspace in a connected AWS account keeps
// its databases: the warning its owner got says those are not affected.
func (d *Databases) DeleteUnfundedDatabases(ctx context.Context, workspace identity.WorkspaceID) (int, error) {
	return d.removeAll(ctx, workspace, true)
}

func (d *Databases) removeAll(ctx context.Context, workspace identity.WorkspaceID, platformOnly bool) (int, error) {
	deleted := 0
	err := pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		q := d.queries.WithTx(tx)
		rows, err := q.LockWorkspaceDatabases(ctx, LockWorkspaceDatabasesParams{WorkspaceID: uuid.UUID(workspace), PlatformOnly: platformOnly})
		if err != nil {
			return fmt.Errorf("lock databases: %w", err)
		}
		for _, row := range rows {
			if _, err := d.remove(ctx, tx, q, LockDatabaseRow(row), false); err != nil {
				return fmt.Errorf("delete database %s: %w", row.Name, err)
			}
			if err := database.Notify(ctx, tx, Channel, row.ID.String()); err != nil {
				return err
			}
		}
		deleted = len(rows)
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("delete workspace databases: %w", err)
	}
	return deleted, nil
}
