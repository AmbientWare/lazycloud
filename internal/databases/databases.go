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
		Message: "the connected AWS account does not let LazyCloud keep database disks; update its connection to add them",
	}
	ErrVolumeLost error = &apitypes.Error{
		Code:    apitypes.Conflict,
		Message: "the database's disk no longer exists; restore a backup into a new database",
	}
)

var namePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

type Config struct {
	MinVolumeGiB, MaxVolumeGiB int32
	// DefaultVolumeGiB is the volume of a durable database created without
	// one.
	DefaultVolumeGiB             int32
	VolumeIOPS, VolumeThroughput int32
	AutoGrow                     AutoGrow
	BackupEvery, BackupRetry     time.Duration
	SyncLagBytes                 int64
	Public                       *edge.TCPAddress
	MaxCredentials               int
	Images                       EngineImages
}

// EC2 refuses a second change to a volume within six hours of the last, so
// Wait is no shorter and one step has to hold what the database writes in
// that time.
type AutoGrow struct {
	AtPercent, StepPercent, StepMinGiB int32
	Wait                               time.Duration
}

// DefaultConfig provisions volumes at the gp3 baseline, which costs nothing
// beyond the volume's size.
func DefaultConfig() Config {
	return Config{
		MinVolumeGiB: 10, MaxVolumeGiB: 16384, DefaultVolumeGiB: 20, VolumeIOPS: 3000, VolumeThroughput: 125,
		AutoGrow:    AutoGrow{AtPercent: 80, StepPercent: 10, StepMinGiB: 10, Wait: 6 * time.Hour},
		BackupEvery: 24 * time.Hour, BackupRetry: time.Hour, SyncLagBytes: 16 << 20, MaxCredentials: 32, Images: pinnedImages(),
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
	SizeGiB          int
	TargetGiB        int
	UsedBytes        int64
	AutoGrowLimitGiB *int
}

type Database struct {
	ID               ID
	Workspace        identity.WorkspaceID
	Name             string
	Engine           apitypes.DatabaseEngine
	MajorVersion     int
	Mode             Mode
	Size             string
	CPUMillis        cpu.Millis
	MemoryBytes      int64
	Volume           *Volume
	Workload         control.WorkloadID
	Container        *execution.ContainerID
	Status           Status
	RestoredFrom     *uuid.UUID
	CreatedAt        time.Time
	HighAvailability bool
	Primary          ID
	// SyncState is nil for Valkey, whose replication is asynchronous.
	SyncState                  *SyncState
	ClusterEpoch               int64
	Public                     bool
	PublicHost, PublicReadHost *string
	PublicPort                 *int
	UpgradeFailure             string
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
	VolumeGiB        *int32
	HighAvailability bool
	Public           bool
}

type RestoreRequest struct {
	Backup           uuid.UUID
	Name             string
	Size             string
	VolumeGiB        int32
	HighAvailability bool
	Public           bool
}

type UpdateRequest struct {
	Size                   *string
	VolumeGiB              *int32
	VolumeAutoGrow         *bool
	VolumeAutoGrowLimitGiB *int32
	HighAvailability       *bool
	Public                 *bool
	MajorVersion           *int32
}

type Deleted struct {
	FinalBackup *uuid.UUID
	KeptBackup  *uuid.UUID
	dropped     []string
}

type plan struct {
	name      string
	engine    engine
	size      billing.DatabaseSize
	durable   bool
	volumeGiB int32
	restore   *uuid.UUID
	ha        bool
	public    bool
}

func nodeCount(ha bool) int64 {
	if ha {
		return 2
	}
	return 1
}

func nameTaken(name string) error {
	return &apitypes.Error{Code: apitypes.Conflict, Message: "a database named " + name + " exists in this workspace"}
}

func sizeNamed(name string) (billing.DatabaseSize, error) {
	size, ok := billing.DatabaseSizeNamed(name)
	if !ok {
		return billing.DatabaseSize{}, apitypes.Invalid("unknown database size %q", name)
	}
	return size, nil
}

func (d *Databases) checkVolume(gib int32) error {
	if gib < d.config.MinVolumeGiB || gib > d.config.MaxVolumeGiB {
		return apitypes.Invalid("a database disk is between %d and %d GiB", d.config.MinVolumeGiB, d.config.MaxVolumeGiB)
	}
	return nil
}

func (d *Databases) Create(ctx context.Context, workspace identity.WorkspaceID, req CreateRequest) (Database, error) {
	e, err := d.config.Images.newest(req.Engine)
	if err != nil {
		return Database{}, err
	}
	size, err := sizeNamed(req.Size)
	if err != nil {
		return Database{}, err
	}
	p := plan{
		name: req.Name, engine: e, size: size, durable: req.Mode == ModeDurable,
		ha: req.HighAvailability, public: req.Public,
	}
	switch {
	case req.Mode != ModeDurable && req.Mode != ModeCache:
		return Database{}, apitypes.Invalid("unknown database mode %q", req.Mode)
	case !p.durable && e.name != apitypes.Valkey:
		return Database{}, apitypes.Invalid("only Valkey runs as a cache; a %s database is durable", e.name)
	case !p.durable && req.VolumeGiB != nil:
		return Database{}, apitypes.Invalid("a cache keeps no data and has no disk")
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
	e, err := d.config.Images.at(apitypes.DatabaseEngine(backup.Engine), backup.MajorVersion)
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
		return Database{}, apitypes.Invalid("a database disk is at most %d GiB", d.config.MaxVolumeGiB)
	}
	return d.create(ctx, workspace, plan{
		name: req.Name, engine: e, size: size, durable: true, volumeGiB: arith.ClampInt32(volume), restore: &req.Backup,
		ha: req.HighAvailability, public: req.Public,
	})
}

func (d *Databases) supported(ctx context.Context, workspace identity.WorkspaceID) error {
	if !d.storage.BlockVolumesSupported() || !d.compute.LaunchesDatabaseHosts() {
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
	if strings.Contains(p.name, "--") {
		return Database{}, apitypes.Invalid("a database name cannot hold --, which parts a database's name from a credential's in its secrets")
	}
	if p.ha && len(p.name) > maxReplicatedName {
		return Database{}, ErrNameTooLongForStandby
	}
	if err := d.supported(ctx, workspace); err != nil {
		return Database{}, err
	}
	if _, err := hostOf(p.name); err != nil {
		return Database{}, err
	}
	var id uuid.UUID
	err := pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		q := d.queries.WithTx(tx)
		if live, err := databaseLive(ctx, q, workspace, p.name); err != nil {
			return err
		} else if live {
			return nameTaken(p.name)
		}
		admit := billing.DatabaseRequest{Workspace: uuid.UUID(workspace)}
		if p.durable {
			admit.VolumeGiB = new(int64(p.volumeGiB) * nodeCount(p.ha))
		}
		if err := billing.AdmitDatabase(ctx, tx, admit); err != nil {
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
		var firstEpoch int64
		if p.restore != nil {
			firstEpoch = laterThanAnyEpochOnABackup()
		}
		release, err := control.DeployDatabase(ctx, tx, workspace, p.engine.spec(p.name, p.size, p.durable))
		if err != nil {
			return err
		}
		id, err = q.InsertDatabase(ctx, InsertDatabaseParams{
			WorkspaceID: uuid.UUID(workspace), Name: p.name, WorkloadID: uuid.UUID(release.Workload), BlockVolumeID: volume,
			Engine: string(p.engine.name), MajorVersion: p.engine.major, Mode: string(mode), RestoredFrom: p.restore,
			SyncState: (*string)(aloneSync(p.engine.name)), FirstEpoch: firstEpoch,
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
		if p.ha {
			err := d.turnOnHighAvailability(ctx, tx, q, workspace, standby{
				root: id, name: p.name, engine: p.engine, size: p.size, durable: p.durable, volumeGiB: p.volumeGiB,
				primaryWorkloadName: p.name,
			}, uuid.UUID(release.Workload))
			if err != nil {
				return err
			}
		}
		if p.public {
			if err := d.setPublic(ctx, tx, q, workspace, p.name, true, p.ha); err != nil {
				return err
			}
		}
		if err := d.setUpCredentials(ctx, q, id, p.engine, rand.Text()); err != nil {
			return err
		}
		root, err := q.LockDatabase(ctx, LockDatabaseParams{WorkspaceID: uuid.UUID(workspace), ID: id})
		if err != nil {
			return fmt.Errorf("lock database: %w", err)
		}
		if err := d.project(ctx, tx, q, root); err != nil {
			return err
		}
		return database.Notify(ctx, tx, Channel, id.String())
	})
	if err != nil {
		return Database{}, fmt.Errorf("create database %s: %w", p.name, err)
	}
	return d.Get(ctx, workspace, ID(id))
}

func (d *Databases) Get(ctx context.Context, workspace identity.WorkspaceID, id ID) (Database, error) {
	row, err := d.queries.DatabaseFacts(ctx, DatabaseFactsParams{
		WorkspaceID: uuid.UUID(workspace), ID: uuid.UUID(id), ReadAliasSuffix: readAliasSuffix,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return Database{}, ErrNotFound
	}
	if err != nil {
		return Database{}, fmt.Errorf("read database: %w", err)
	}
	views, err := d.views(ctx, []DatabaseFactsRow{row})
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
	rows, err := d.queries.WorkspaceDatabaseFacts(ctx, WorkspaceDatabaseFactsParams{
		WorkspaceID: uuid.UUID(workspace), Name: name, AfterName: after, MaxRows: size + 1, ReadAliasSuffix: readAliasSuffix,
	})
	if err != nil {
		return Page{}, fmt.Errorf("list databases: %w", err)
	}
	rows, more := database.Page(rows, size)
	all := make([]DatabaseFactsRow, len(rows))
	for n, row := range rows {
		all[n] = DatabaseFactsRow(row)
	}
	page := Page{}
	if page.Databases, err = d.views(ctx, all); err != nil {
		return Page{}, err
	}
	if more {
		page.NextCursor = new(apitypes.EncodeCursor(all[len(all)-1].DatabaseFact.Name))
	}
	return page, nil
}

func (d *Databases) views(ctx context.Context, all []DatabaseFactsRow) ([]Database, error) {
	primaries := make([]DatabaseFact, len(all))
	for n, f := range all {
		primaries[n] = f.DatabaseFact_2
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

func (d *Databases) view(f DatabaseFactsRow, status Status) (Database, error) {
	root, primary := f.DatabaseFact, f.DatabaseFact_2
	e, err := d.config.Images.newest(apitypes.DatabaseEngine(root.Engine))
	if err != nil {
		return Database{}, err
	}
	out := Database{
		HighAvailability: root.HighAvailability, Primary: ID(primary.ID),
		SyncState: (*SyncState)(root.SyncState), ClusterEpoch: root.ClusterEpoch,
		ID: ID(root.ID), Workspace: identity.WorkspaceID(root.WorkspaceID), Name: root.Name, Engine: e.name,
		MajorVersion: int(root.MajorVersion), Mode: Mode(root.Mode), Size: primary.Size, Workload: control.WorkloadID(primary.WorkloadID),
		Container: (*execution.ContainerID)(primary.ContainerID), Status: status, RestoredFrom: root.RestoredFrom, CreatedAt: root.CreatedAt,
		UpgradeFailure: f.UpgradeFailure,
	}
	if f.ResizeTo != nil {
		out.Size = *f.ResizeTo
	}
	out.Public = f.PublicID != nil
	if address, port, err := d.tcpEdge(); out.Public && err == nil {
		out.PublicHost, out.PublicPort = new(address.Host(*f.PublicID, e.port)), &port
		if f.PublicReadID != nil {
			out.PublicReadHost = new(address.Host(*f.PublicReadID, e.port))
		}
	}
	if size, ok := billing.DatabaseSizeNamed(out.Size); ok {
		out.CPUMillis, out.MemoryBytes = size.CPUMillis, size.MemoryBytes
	}
	if primary.BlockVolumeID != nil {
		out.Volume = &Volume{SizeGiB: int(primary.VolumeGib), TargetGiB: int(primary.VolumeTargetGib), UsedBytes: f.VolumeUsedBytes}
		if limit := f.VolumeAutoGrowLimitGib; limit != nil {
			out.Volume.AutoGrowLimitGiB = new(int(*limit))
		}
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
	err := d.change(ctx, workspace, id, "update", func(tx pgx.Tx, q *Queries, row LockDatabaseRow) error {
		if err := d.update(ctx, tx, q, row, req); err != nil {
			return err
		}
		if req.Public == nil && req.HighAvailability == nil {
			return nil
		}
		root, err := q.LockDatabase(ctx, LockDatabaseParams{WorkspaceID: row.WorkspaceID, ID: row.ID})
		if err != nil {
			return fmt.Errorf("lock database: %w", err)
		}
		return d.project(ctx, tx, q, root)
	})
	if err != nil {
		return Database{}, err
	}
	return d.Get(ctx, workspace, id)
}

func fitsMemory(used *int64, size billing.DatabaseSize) error {
	room := size.MemoryBytes / 100 * valkeyDurableMemoryPercent
	switch {
	case used == nil:
		return &apitypes.Error{Code: apitypes.Conflict, Message: "the database has not reported how much memory its data takes; " +
			"stop it, start it and choose a smaller size once it is ready"}
	case *used > room:
		return &apitypes.Error{Code: apitypes.Conflict, Message: fmt.Sprintf(
			"the database holds %d MiB in memory and %s keeps %d MiB; delete data or choose a larger size", *used>>20, size.Name, room>>20)}
	}
	return nil
}

func (d *Databases) update(ctx context.Context, tx pgx.Tx, q *Queries, row LockDatabaseRow, req UpdateRequest) error {
	workspace := identity.WorkspaceID(row.WorkspaceID)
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
	if err := c.notUpgrading(); err != nil && (!c.failed() || req.HighAvailability != nil || req.MajorVersion != nil) {
		return err
	}
	if to := req.MajorVersion; to != nil {
		if req != (UpdateRequest{MajorVersion: to}) {
			return apitypes.Invalid("change a database's version on its own, without another change")
		}
		return d.startUpgrade(ctx, tx, q, c, *to)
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
		from := size
		if size, err = sizeNamed(*req.Size); err != nil {
			return err
		}
		if apitypes.DatabaseEngine(row.Engine) == apitypes.Valkey && Mode(row.Mode) == ModeDurable && size.MemoryBytes < from.MemoryBytes {
			if err := fitsMemory(c.primary.MemoryUsedBytes, size); err != nil {
				return err
			}
		}
	}
	volume := c.primary.VolumeTargetGib
	grow := req.VolumeGiB != nil && *req.VolumeGiB != volume
	if grow {
		switch {
		case c.primary.BlockVolumeID == nil:
			return apitypes.Invalid("a cache keeps no data and has no disk")
		case *req.VolumeGiB < volume:
			return apitypes.Invalid("a database disk only grows; it is %d GiB", volume)
		}
		if err := d.checkVolume(*req.VolumeGiB); err != nil {
			return err
		}
		volume = *req.VolumeGiB
	}
	limit, err := d.setVolumeAutoGrow(ctx, q, row, req, volume)
	if err != nil {
		return err
	}
	ha := row.HighAvailability
	if req.HighAvailability != nil {
		ha = *req.HighAvailability
	}
	add, drop := ha && !row.HighAvailability, !ha && row.HighAvailability
	if req.Public != nil {
		if err := d.setPublic(ctx, tx, q, workspace, row.Name, *req.Public, ha && row.HighAvailability); err != nil {
			return err
		}
	}
	if !resize && !grow && !add && !drop && limit == 0 {
		return nil
	}
	admit := billing.DatabaseRequest{Workspace: row.WorkspaceID, Database: &row.ID}
	if c.primary.BlockVolumeID != nil && (grow || add || limit > 0) {
		admit.VolumeGiB = new(int64(max(volume, limit)) * nodeCount(ha))
	}
	if err := billing.AdmitDatabase(ctx, tx, admit); err != nil {
		return err
	}
	if !resize && !grow && !add && !drop {
		return nil
	}
	if drop {
		if err := d.turnOffHighAvailability(ctx, tx, q, c); err != nil {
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
		if err := q.MarkVolumeGrown(ctx, row.ID); err != nil {
			return fmt.Errorf("record the volume's growth: %w", err)
		}
	}
	if add {
		e, err := d.runnableEngine(row.Engine, row.MajorVersion)
		if err != nil {
			return err
		}
		running, err := sizeNamed(c.primary.Size)
		if err != nil {
			return err
		}
		if err := d.deployNode(ctx, tx, c, c.primary, running); err != nil {
			return err
		}
		err = d.turnOnHighAvailability(ctx, tx, q, workspace, standby{
			root: row.ID, name: row.Name, engine: e, size: size, durable: Mode(row.Mode) == ModeDurable, volumeGiB: volume,
			primaryWorkloadName: c.primary.WorkloadName,
		}, c.primary.WorkloadID)
		if err != nil {
			return err
		}
		if err := reread(); err != nil {
			return err
		}
		if _, err := d.placeStandby(ctx, tx, q, c); err != nil {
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
}

func (d *Databases) Start(ctx context.Context, workspace identity.WorkspaceID, id ID) (Database, error) {
	err := d.change(ctx, workspace, id, "start", func(tx pgx.Tx, q *Queries, row LockDatabaseRow) error {
		c, err := d.cluster(ctx, q, row)
		if err != nil {
			return err
		}
		if err := c.notUpgrading(); err != nil && !c.failed() {
			return err
		}
		if storage.BlockVolumeState(c.primary.VolumeState) == storage.BlockVolumeLost {
			return ErrVolumeLost
		}
		if err := billing.AdmitDatabase(ctx, tx, billing.DatabaseRequest{Workspace: row.WorkspaceID, Database: &row.ID}); err != nil {
			return err
		}
		if !c.primary.active() || !c.primary.Serving {
			if err := q.BeginEpoch(ctx, row.ID); err != nil {
				return fmt.Errorf("begin an epoch of database %s: %w", row.ID, err)
			}
		}
		if c.failed() {
			return d.retryUpgrade(ctx, tx, q, c)
		}
		return d.startNodes(ctx, tx, c)
	})
	if err != nil {
		return Database{}, err
	}
	return d.Get(ctx, workspace, id)
}

func laterThanAnyEpochOnABackup() int64 { return time.Now().Unix() }

func (d *Databases) startNodes(ctx context.Context, tx pgx.Tx, c cluster) error {
	for _, n := range c.nodes() {
		if err := d.startNode(ctx, tx, c, n); err != nil {
			return err
		}
	}
	return nil
}

func (d *Databases) startNode(ctx context.Context, tx pgx.Tx, c cluster, n ClusterNodesRow) error {
	if n.Replica && !n.Placed {
		return nil
	}
	return control.SetDatabaseWorkload(ctx, tx, c.workspace(), control.WorkloadID(n.WorkloadID), control.WorkloadActive)
}

func (d *Databases) stopNodes(ctx context.Context, tx pgx.Tx, q *Queries, c cluster) error {
	if c.sync() {
		if err := commitSync(ctx, q, c.root, SyncSolo); err != nil {
			return err
		}
	}
	for _, n := range slices.Backward(c.nodes()) {
		if err := control.SetDatabaseWorkload(ctx, tx, c.workspace(), control.WorkloadID(n.WorkloadID), control.WorkloadStopped); err != nil {
			return err
		}
	}
	return nil
}

func (d *Databases) Stop(ctx context.Context, workspace identity.WorkspaceID, id ID) (Database, error) {
	err := d.change(ctx, workspace, id, "stop", func(tx pgx.Tx, q *Queries, row LockDatabaseRow) error {
		c, err := d.cluster(ctx, q, row)
		if err != nil {
			return err
		}
		if c.upgradeAt(upgradePrepare, upgradeBackUp) {
			return d.endUpgrade(ctx, tx, q, c, upgradeEnd{version: *c.root.UpgradeFrom})
		}
		return d.stopNodes(ctx, tx, q, c)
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
		if out, err = d.remove(ctx, tx, q, row, finalBackup); err != nil {
			return err
		}
		return d.refuseReceived(ctx, tx, workspace, out.dropped)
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
			if out.KeptBackup, err = d.keepBackupFromBefore(ctx, tx, c); err != nil {
				return Deleted{}, err
			}
			backup, err := d.storage.RequestBlockVolumeSnapshot(ctx, tx, storage.BlockVolumeSnapshotRequest{
				Volume: *c.primary.BlockVolumeID, Kind: storage.BlockVolumeSnapshotFinal,
			})
			switch {
			case errors.Is(err, storage.ErrBlockVolumeNotSnapshottable) && out.KeptBackup != nil:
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
	credentials, err := q.DatabaseCredentials(ctx, row.ID)
	if err != nil {
		return Deleted{}, fmt.Errorf("read the credentials: %w", err)
	}
	names := []CredentialName{DefaultCredential}
	for _, c := range credentials {
		if !c.IsDefault {
			names = append(names, CredentialName(c.Name))
		}
	}
	for _, name := range names {
		dropped, err := d.dropCredentialSecrets(ctx, tx, q, workspace, row.Name, name)
		if err != nil {
			return Deleted{}, err
		}
		out.dropped = append(out.dropped, dropped...)
	}
	if err := q.DeleteCredentials(ctx, row.ID); err != nil {
		return Deleted{}, fmt.Errorf("delete the credentials: %w", err)
	}
	if err := d.setPublic(ctx, tx, q, workspace, row.Name, false, false); err != nil {
		return Deleted{}, err
	}
	for _, n := range c.nodes() {
		err := control.SetDatabaseWorkload(ctx, tx, workspace, control.WorkloadID(n.WorkloadID), control.WorkloadDeleted)
		if err != nil && !errors.Is(err, control.ErrNotFound) {
			return Deleted{}, err
		}
	}
	return out, nil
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
