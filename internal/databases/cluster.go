package databases

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/control"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/pick"
	"github.com/AmbientWare/lazycloud/internal/storage"
)

type Role string

const (
	RolePrimary Role = "primary"
	RoleStandby Role = "standby"
)

type SyncState string

const (
	SyncSolo SyncState = "solo"
	SyncSync SyncState = "sync"
)

const (
	readAliasSuffix = "-ro"
	replicaSuffix   = "_r1"
	// A database's read address is its name and readAliasSuffix in one DNS
	// label, which holds 63 characters.
	maxReplicatedName = 63 - len(readAliasSuffix)
)

var ErrNameTooLongForStandby error = &apitypes.Error{
	Code:    apitypes.InvalidRequest,
	Message: fmt.Sprintf("a database with high availability has a name of at most %d characters, so its read address fits in a host name", maxReplicatedName),
}

func readAlias(name string) string { return name + readAliasSuffix }

func aloneSync(engine apitypes.DatabaseEngine) *SyncState {
	if engine != apitypes.Postgres {
		return nil
	}
	return new(SyncSolo)
}

type Node struct {
	ID           ID
	Name         string
	Role         Role
	Workload     control.WorkloadID
	Container    *execution.ContainerID
	Volume       *Volume
	Region, Zone *string
	Status       Status
	Streaming    bool
	LagBytes     int64
}

func (d *Databases) Nodes(ctx context.Context, workspace identity.WorkspaceID, ids ...ID) (map[ID][]Node, error) {
	rows, err := d.queries.DatabaseNodeFacts(ctx, DatabaseNodeFactsParams{WorkspaceID: uuid.UUID(workspace), Ids: database.IDs[uuid.UUID](ids)})
	if err != nil {
		return nil, fmt.Errorf("read the nodes of the databases: %w", err)
	}
	facts := make([]DatabaseFact, len(rows))
	behind := map[uuid.UUID]int64{}
	for n, row := range rows {
		facts[n] = row.DatabaseFact
		if row.IsPrimary && Role(row.ReportedRole) == RolePrimary && row.PeerConnected {
			behind[row.RootID] = row.LagBytes
		}
	}
	statuses, err := d.statuses(ctx, facts)
	if err != nil {
		return nil, err
	}
	out := make(map[ID][]Node, len(ids))
	for n, row := range rows {
		f := row.DatabaseFact
		node := Node{
			ID: ID(f.ID), Name: f.Name, Role: RoleStandby, Workload: control.WorkloadID(f.WorkloadID),
			Container: (*execution.ContainerID)(f.ContainerID), Region: f.Region, Zone: f.Zone, Status: statuses[n],
		}
		switch {
		case row.IsPrimary:
			node.Role = RolePrimary
		case Role(row.ReportedRole) == RoleStandby && row.PeerConnected:
			node.Streaming, node.LagBytes = true, row.LagBytes
			if lag, ok := behind[row.RootID]; ok {
				node.LagBytes = lag
			}
		}
		if f.BlockVolumeID != nil {
			node.Volume = &Volume{SizeGiB: int(f.VolumeGib), TargetGiB: int(f.VolumeTargetGib)}
		}
		out[ID(row.RootID)] = append(out[ID(row.RootID)], node)
	}
	return out, nil
}

type cluster struct {
	root    LockDatabaseRow
	primary ClusterNodesRow
	standby *ClusterNodesRow
}

func (d *Databases) cluster(ctx context.Context, q *Queries, root LockDatabaseRow) (cluster, error) {
	rows, err := q.ClusterNodes(ctx, ClusterNodesParams{
		ID: root.ID, ReadAlias: readAlias(root.Name), SilentSeconds: compute.SilentAfter.Seconds(),
		HeartbeatSeconds: compute.ServerHeartbeatFresh.Seconds(), ServingSeconds: compute.HostsReconnected.Seconds(),
		UnconvertedExit: unconvertedExit, StartFailureLimit: execution.StartFailureLimit,
	})
	if err != nil {
		return cluster{}, fmt.Errorf("read the nodes of database %s: %w", root.ID, err)
	}
	c := cluster{root: root}
	found := false
	for n := range rows {
		if rows[n].IsPrimary {
			c.primary, found = rows[n], true
		} else {
			c.standby = &rows[n]
		}
	}
	if !found {
		return cluster{}, ErrNotFound
	}
	return c, nil
}

func (n ClusterNodesRow) active() bool {
	return control.WorkloadState(n.DesiredState) == control.WorkloadActive
}

func (n ClusterNodesRow) standing() bool {
	return n.Serving && Role(n.ReportedRole) == RoleStandby
}

func (n ClusterNodesRow) leading() bool {
	return n.Ready && Role(n.ReportedRole) == RolePrimary
}

func (n ClusterNodesRow) streaming() bool { return n.standing() && n.PeerConnected }

func (c cluster) workspace() identity.WorkspaceID { return identity.WorkspaceID(c.root.WorkspaceID) }

func (c cluster) nodes() []ClusterNodesRow {
	if c.standby == nil {
		return []ClusterNodesRow{c.primary}
	}
	return []ClusterNodesRow{c.primary, *c.standby}
}

func (c cluster) sync() bool {
	return c.root.SyncState != nil && SyncState(*c.root.SyncState) == SyncSync
}

// A Postgres standby holds every commit its primary confirmed only while
// the primary requires it for each one, and a standby of either engine
// only once it has streamed from this primary since its container started.
func (c cluster) promotable() bool {
	s := c.standby
	return s != nil && s.active() && s.standing() && s.Streamed && (c.root.SyncState == nil || c.sync())
}

func (c cluster) primaryUnreachable() bool {
	return c.standby != nil && c.standby.standing() && !c.standby.PeerConnected
}

func (c cluster) primaryDown() bool {
	p := c.primary
	return p.active() && (!p.Running || p.HostSilent && c.primaryUnreachable())
}

func (c cluster) standbyLost() bool { return c.standby == nil || !c.standby.Running }

func (c cluster) switchable() bool {
	return c.promotable() && c.standby.streaming() && c.standby.Current
}

func (c cluster) readsFrom() ClusterNodesRow {
	if c.standby != nil && c.standby.streaming() {
		return *c.standby
	}
	return c.primary
}

func (c cluster) unplaced() bool {
	s := c.standby
	return s != nil && s.Replica && !s.Placed && c.primary.Region != nil && c.primary.Zone != nil
}

func (c cluster) misplaced() bool {
	s, p := c.standby, c.primary
	return s != nil && s.Zone != nil && p.Zone != nil && *s.Zone == *p.Zone &&
		p.Running && !p.HostSilent && !c.primaryUnreachable()
}

func (c cluster) leavesSpot() bool {
	return c.primary.OnSpot && c.switchable() && !c.standby.OnSpot
}

func (c cluster) returnsToSpot() bool {
	p := c.primary
	return c.root.ResizeTo == nil && c.switchable() && c.standby.SpotReady && !c.standby.OnSpot &&
		p.Serving && p.Current && !p.HostSilent && !p.OnSpot
}

func (c cluster) resizeNext() (next *ClusterNodesRow, done bool) {
	target := *c.root.ResizeTo
	switch {
	case c.standby != nil && c.standby.Size != target:
		return c.standby, false
	case c.primary.Size == target:
		return nil, true
	case c.standby == nil || !c.primary.active() || c.switchable():
		return &c.primary, false
	}
	return nil, false
}

func (c cluster) due() bool {
	if c.upgrading() {
		return !c.failed() || c.primary.active()
	}
	if c.root.ResizeTo != nil {
		if next, done := c.resizeNext(); next != nil || done {
			return true
		}
	}
	if !c.root.HighAvailability {
		return false
	}
	return c.unplaced() || c.misplaced() || c.leavesSpot() || c.returnsToSpot() || c.primaryDown() && c.promotable() || c.sync() && c.standbyLost() ||
		!c.readsFrom().ReadsHere
}

func (c cluster) silentIn() (time.Duration, bool) {
	p := c.primary
	if !c.promotable() || !c.primaryUnreachable() || !p.active() || !p.Running || p.HostSilent || p.SilentInSeconds <= 0 {
		return 0, false
	}
	return time.Duration(p.SilentInSeconds * float64(time.Second)), true
}

type ClusterPass struct {
	Settled int
	Again   *time.Time
}

func (d *Databases) SettleClusters(ctx context.Context, logger *slog.Logger) (ClusterPass, error) {
	var out ClusterPass
	var after uuid.UUID
	var again time.Time
	for ctx.Err() == nil {
		rows, err := d.queries.Clusters(ctx, ClustersParams{After: after, MaxRows: passBatch})
		if err != nil {
			return out, fmt.Errorf("read databases with standbys: %w", err)
		}
		for _, row := range rows {
			wait, settled, err := d.settleIfDue(ctx, LockDatabaseRow(row))
			switch {
			case err == nil:
			case ctx.Err() != nil:
				return out, fmt.Errorf("settle database %s: %w", row.ID, err)
			default:
				logger.WarnContext(ctx, "settling a database's nodes failed", "database", row.ID.String(), "error", err)
				continue
			}
			if settled {
				out.Settled++
			}
			if wait > 0 {
				again = pick.EarlierSet(again, time.Now().Add(wait))
			}
		}
		if len(rows) < passBatch {
			break
		}
		after = rows[len(rows)-1].ID
	}
	out.Again = pick.NilIfZero(again)
	return out, nil
}

func (d *Databases) settleIfDue(ctx context.Context, root LockDatabaseRow) (wait time.Duration, settled bool, err error) {
	c, err := d.cluster(ctx, d.queries, root)
	if errors.Is(err, ErrNotFound) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if !c.due() {
		wait, _ = c.silentIn()
		return wait, false, nil
	}
	err = pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		q := d.queries.WithTx(tx)
		locked := func() (c cluster, live bool, err error) {
			row, err := q.LockDatabase(ctx, LockDatabaseParams{WorkspaceID: root.WorkspaceID, ID: root.ID})
			if errors.Is(err, pgx.ErrNoRows) {
				return cluster{}, false, nil
			}
			if err != nil {
				return cluster{}, false, fmt.Errorf("lock database: %w", err)
			}
			c, err = d.cluster(ctx, q, row)
			return c, err == nil, err
		}
		c, live, err := locked()
		if err != nil || !live {
			return err
		}
		if c.upgrading() {
			if settled, err = d.upgrade(ctx, tx, q, c); err != nil {
				return err
			}
		} else {
			for _, step := range []func(context.Context, pgx.Tx, *Queries, cluster) (bool, error){
				d.replaceStandby, d.placeStandby, d.leaveSpot, d.returnToSpot, d.failOver, d.resize,
			} {
				if c, _, err = locked(); err != nil {
					return err
				}
				did, err := step(ctx, tx, q, c)
				if err != nil {
					return err
				}
				settled = settled || did
			}
		}
		if !settled {
			return nil
		}
		return database.Notify(ctx, tx, Channel, root.ID.String())
	})
	if err != nil {
		return 0, false, fmt.Errorf("settle database %s: %w", root.ID, err)
	}
	return 0, settled, nil
}

// failOver's caller holds the database's row lock. A promotion changes the
// primary, the sync state, the epoch and both addresses in that one
// transaction, so no reader sees one of them without the others.
func (d *Databases) failOver(ctx context.Context, tx pgx.Tx, q *Queries, c cluster) (bool, error) {
	if !c.root.HighAvailability {
		return false, nil
	}
	if c.primaryDown() && c.promotable() {
		return true, d.promote(ctx, tx, q, c)
	}
	alone := c.sync() && c.standbyLost()
	if alone {
		if err := commitSync(ctx, q, c.root, SyncSolo); err != nil {
			return false, err
		}
	}
	moved, err := c.routeReads(ctx, tx)
	return alone || moved, err
}

func (d *Databases) leaveSpot(ctx context.Context, tx pgx.Tx, _ *Queries, c cluster) (bool, error) {
	if !c.root.HighAvailability || !c.leavesSpot() {
		return false, nil
	}
	return true, d.replaceContainer(ctx, tx, c.primary)
}

func (d *Databases) returnToSpot(ctx context.Context, tx pgx.Tx, _ *Queries, c cluster) (bool, error) {
	if !c.root.HighAvailability || !c.returnsToSpot() {
		return false, nil
	}
	return true, d.replaceContainer(ctx, tx, *c.standby)
}

func (d *Databases) replaceContainer(ctx context.Context, tx pgx.Tx, n ClusterNodesRow) error {
	if n.ServingReleaseID == nil {
		return nil
	}
	return execution.ReplaceServingContainers(ctx, tx, []uuid.UUID{*n.ServingReleaseID}, nil)
}

func (d *Databases) promote(ctx context.Context, tx pgx.Tx, q *Queries, c cluster) error {
	to := c.standby
	_, err := q.SetPrimary(ctx, SetPrimaryParams{ID: c.root.ID, FromPrimaryID: c.primary.ID, PrimaryID: to.ID, Epoch: c.root.ClusterEpoch})
	if err != nil {
		return fmt.Errorf("promote node %s of database %s: %w", to.ID, c.root.ID, err)
	}
	if err := q.ForgetStreaming(ctx, c.root.ID); err != nil {
		return fmt.Errorf("forget what the nodes of database %s streamed: %w", c.root.ID, err)
	}
	if err := execution.BillDatabaseNode(ctx, tx, to.WorkloadID, false); err != nil {
		return err
	}
	if err := execution.BillDatabaseNode(ctx, tx, c.primary.WorkloadID, true); err != nil {
		return err
	}
	for _, alias := range []string{c.root.Name, readAlias(c.root.Name)} {
		if err := execution.RepointPodAlias(ctx, tx, c.workspace(), alias, to.WorkloadID); err != nil {
			return err
		}
	}
	return nil
}

func (c cluster) routeReads(ctx context.Context, tx pgx.Tx) (bool, error) {
	to := c.readsFrom()
	if !c.root.HighAvailability || to.ReadsHere {
		return false, nil
	}
	return true, execution.RepointPodAlias(ctx, tx, c.workspace(), readAlias(c.root.Name), to.WorkloadID)
}

func (d *Databases) placeStandby(ctx context.Context, tx pgx.Tx, q *Queries, c cluster) (bool, error) {
	if !c.unplaced() {
		return false, nil
	}
	if err := q.PlaceNode(ctx, PlaceNodeParams{ID: c.standby.ID, Region: *c.primary.Region, AvoidZone: *c.primary.Zone}); err != nil {
		return false, fmt.Errorf("place the standby of database %s: %w", c.root.ID, err)
	}
	if !c.primary.active() {
		return true, nil
	}
	return true, control.SetDatabaseWorkload(ctx, tx, c.workspace(), control.WorkloadID(c.standby.WorkloadID), control.WorkloadActive)
}

func (d *Databases) resize(ctx context.Context, tx pgx.Tx, q *Queries, c cluster) (bool, error) {
	if c.root.ResizeTo == nil {
		return false, nil
	}
	next, done := c.resizeNext()
	switch {
	case done:
		if err := q.SetResize(ctx, SetResizeParams{ID: c.root.ID}); err != nil {
			return false, fmt.Errorf("end the resize of database %s: %w", c.root.ID, err)
		}
		return true, nil
	case next == nil:
		return false, nil
	}
	size, err := sizeNamed(*c.root.ResizeTo)
	if err != nil {
		return false, err
	}
	if err := d.deployNode(ctx, tx, c, *next, size); err != nil {
		return false, err
	}
	return true, nil
}

func (c cluster) deploy(ctx context.Context, tx pgx.Tx, n ClusterNodesRow, e engine, size billing.DatabaseSize) (control.DatabaseRelease, error) {
	return control.DeployDatabase(ctx, tx, c.workspace(), e.spec(n.WorkloadName, size, Mode(c.root.Mode) == ModeDurable))
}

func (d *Databases) deployNode(ctx context.Context, tx pgx.Tx, c cluster, n ClusterNodesRow, size billing.DatabaseSize) error {
	e, err := d.runnableEngine(c.root.Engine, c.root.MajorVersion)
	if err != nil {
		return err
	}
	release, err := c.deploy(ctx, tx, n, e, size)
	if err != nil {
		return err
	}
	if n.active() {
		return nil
	}
	return control.SetDatabaseWorkload(ctx, tx, c.workspace(), release.Workload, control.WorkloadStopped)
}

type standby struct {
	root                uuid.UUID
	name                string
	engine              engine
	size                billing.DatabaseSize
	durable             bool
	volumeGiB           int32
	primaryWorkloadName string
}

func (d *Databases) addStandby(ctx context.Context, tx pgx.Tx, q *Queries, workspace identity.WorkspaceID, s standby) error {
	var volume *uuid.UUID
	if s.durable {
		created, err := d.storage.CreateBlockVolume(ctx, tx, workspace, storage.BlockVolumeSpec{
			SizeGiB: s.volumeGiB, IOPS: d.config.VolumeIOPS, Throughput: d.config.VolumeThroughput,
		})
		if err != nil {
			return err
		}
		volume = &created
	}
	workload := s.name + replicaSuffix
	if workload == s.primaryWorkloadName {
		workload = s.name
	}
	release, err := control.DeployDatabase(ctx, tx, workspace, s.engine.spec(workload, s.size, s.durable))
	if err != nil {
		return err
	}
	if err := control.SetDatabaseWorkload(ctx, tx, workspace, release.Workload, control.WorkloadStopped); err != nil {
		return err
	}
	_, err = q.InsertReplica(ctx, InsertReplicaParams{
		Name: s.name + replicaSuffix, WorkloadID: uuid.UUID(release.Workload), BlockVolumeID: volume, ReplicaOf: s.root,
	})
	if err != nil {
		return fmt.Errorf("insert the standby of database %s: %w", s.name, err)
	}
	return nil
}

func (d *Databases) turnOnHighAvailability(ctx context.Context, tx pgx.Tx, q *Queries, workspace identity.WorkspaceID, s standby, primaryWorkload uuid.UUID) error {
	if len(s.name) > maxReplicatedName {
		return ErrNameTooLongForStandby
	}
	if err := d.addStandby(ctx, tx, q, workspace, s); err != nil {
		return err
	}
	if err := q.SetHighAvailability(ctx, SetHighAvailabilityParams{ID: s.root, HighAvailability: true}); err != nil {
		return fmt.Errorf("record the standby of database %s: %w", s.name, err)
	}
	alias := readAlias(s.name)
	if _, err := hostOf(alias); err != nil {
		return err
	}
	if err := execution.AllocatePodAlias(ctx, tx, workspace, alias, primaryWorkload); err != nil {
		return err
	}
	public, err := d.publicID(ctx, q, workspace, s.name)
	if err != nil || public == nil {
		return err
	}
	return d.openPublic(ctx, tx, q, workspace, alias)
}

func (d *Databases) turnOffHighAvailability(ctx context.Context, tx pgx.Tx, q *Queries, c cluster) error {
	if err := d.removeStandby(ctx, tx, q, c); err != nil {
		return err
	}
	if c.primary.OnSpot {
		if err := d.replaceContainer(ctx, tx, c.primary); err != nil {
			return err
		}
	}
	if err := execution.UnpublishPodAlias(ctx, tx, c.workspace(), readAlias(c.root.Name)); err != nil {
		return err
	}
	if err := q.SetHighAvailability(ctx, SetHighAvailabilityParams{ID: c.root.ID, HighAvailability: false}); err != nil {
		return fmt.Errorf("record that database %s has no standby: %w", c.root.ID, err)
	}
	return nil
}

func (d *Databases) replaceStandby(ctx context.Context, tx pgx.Tx, q *Queries, c cluster) (bool, error) {
	if !c.misplaced() {
		return false, nil
	}
	e, err := d.runnableEngine(c.root.Engine, c.root.MajorVersion)
	if err != nil {
		return false, err
	}
	size, err := sizeNamed(c.primary.Size)
	if err != nil {
		return false, err
	}
	if err := d.removeStandby(ctx, tx, q, c); err != nil {
		return false, err
	}
	err = d.addStandby(ctx, tx, q, c.workspace(), standby{
		root: c.root.ID, name: c.root.Name, engine: e, size: size, durable: Mode(c.root.Mode) == ModeDurable,
		volumeGiB: c.primary.VolumeTargetGib, primaryWorkloadName: c.primary.WorkloadName,
	})
	if err != nil {
		return false, err
	}
	return true, nil
}

func (d *Databases) removeStandby(ctx context.Context, tx pgx.Tx, q *Queries, c cluster) error {
	gone := c.standby
	if gone == nil {
		return fmt.Errorf("database %s has no standby to remove", c.root.ID)
	}
	row := gone.ID
	if c.primary.ID != c.root.ID {
		row = c.primary.ID
	}
	if err := q.MarkDatabaseDeleted(ctx, row); err != nil {
		return fmt.Errorf("mark the standby deleted: %w", err)
	}
	if row == gone.ID {
		if c.sync() {
			if err := commitSync(ctx, q, c.root, SyncSolo); err != nil {
				return err
			}
		}
	} else if err := d.adoptPrimary(ctx, q, c); err != nil {
		return err
	}
	if err := q.DeleteNodeReports(ctx, c.root.ID); err != nil {
		return fmt.Errorf("delete the node reports of database %s: %w", c.root.ID, err)
	}
	if gone.BlockVolumeID != nil {
		if err := d.storage.DeleteBlockVolume(ctx, tx, *gone.BlockVolumeID); err != nil {
			return err
		}
	}
	err := control.SetDatabaseWorkload(ctx, tx, c.workspace(), control.WorkloadID(gone.WorkloadID), control.WorkloadDeleted)
	if err != nil && !errors.Is(err, control.ErrNotFound) {
		return err
	}
	if !c.primary.ReadsHere {
		return execution.RepointPodAlias(ctx, tx, c.workspace(), readAlias(c.root.Name), c.primary.WorkloadID)
	}
	return nil
}

func (d *Databases) adoptPrimary(ctx context.Context, q *Queries, c cluster) error {
	root, row := c.root.ID, c.primary.ID
	if err := q.ReleaseDeletedNodeVolume(ctx, row); err != nil {
		return fmt.Errorf("release the replica's volume: %w", err)
	}
	if err := q.ExchangeWorkloads(ctx, ExchangeWorkloadsParams{Root: root, Replica: row}); err != nil {
		return fmt.Errorf("exchange the nodes' workloads: %w", err)
	}
	if err := q.SetNodeVolume(ctx, SetNodeVolumeParams{ID: root, BlockVolumeID: c.primary.BlockVolumeID}); err != nil {
		return fmt.Errorf("give the database its primary's volume: %w", err)
	}
	if err := q.SetNodeVolume(ctx, SetNodeVolumeParams{ID: row, BlockVolumeID: c.standby.BlockVolumeID}); err != nil {
		return fmt.Errorf("give the replica the standby's volume: %w", err)
	}
	_, err := q.SetPrimary(ctx, SetPrimaryParams{ID: root, FromPrimaryID: row, PrimaryID: root, Epoch: c.root.ClusterEpoch})
	if err != nil {
		return fmt.Errorf("make database %s its own primary: %w", root, err)
	}
	return nil
}
