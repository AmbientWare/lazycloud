package databases

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/control"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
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

type ReplicaZone string

const (
	ReplicaZoneSame      ReplicaZone = "same"
	ReplicaZoneDifferent ReplicaZone = "different"
)

const (
	readAliasSuffix = "-ro"
	replicaSuffix   = "_r1"
	// A database's read address is its name and readAliasSuffix in one DNS
	// label, which holds 63 characters.
	maxReplicatedName = 63 - len(readAliasSuffix)
)

var ErrNameTooLongForReplica error = &apitypes.Error{
	Code:    apitypes.InvalidRequest,
	Message: fmt.Sprintf("a database with a replica has a name of at most %d characters, so its read address fits in a host name", maxReplicatedName),
}

func aloneSync(engine apitypes.DatabaseEngine) *SyncState {
	if engine != apitypes.Postgres {
		return nil
	}
	return new(SyncSolo)
}

func replicaZones() []ReplicaZone {
	return []ReplicaZone{ReplicaZoneSame, ReplicaZoneDifferent}
}

func replicaZone(zone *ReplicaZone) (ReplicaZone, error) {
	switch {
	case zone == nil:
		return ReplicaZoneSame, nil
	case slices.Contains(replicaZones(), *zone):
		return *zone, nil
	}
	return "", apitypes.Invalid("unknown replica zone %q", *zone)
}

type Node struct {
	ID        ID
	Name      string
	Role      Role
	Workload  control.WorkloadID
	Container *execution.ContainerID
	Volume    *Volume
	// Region and Zone are where the node's volume is, or its launched host
	// when it has no volume, and nil until one of them has a place.
	Region, Zone *string
	Status       Status
	Streaming    bool
	LagBytes     int64
}

func (d *Databases) Nodes(ctx context.Context, workspace identity.WorkspaceID, id ID) ([]Node, error) {
	rows, err := d.queries.DatabaseNodeFacts(ctx, DatabaseNodeFactsParams{WorkspaceID: uuid.UUID(workspace), ID: uuid.UUID(id)})
	if err != nil {
		return nil, fmt.Errorf("read the nodes of database %s: %w", id, err)
	}
	if len(rows) == 0 {
		return nil, ErrNotFound
	}
	facts := make([]DatabaseFact, len(rows))
	var behind *int64
	for n, row := range rows {
		facts[n] = row.DatabaseFact
		if row.IsPrimary && Role(row.ReportedRole) == RolePrimary && row.PeerConnected {
			behind = &row.LagBytes
		}
	}
	statuses, err := d.statuses(ctx, facts)
	if err != nil {
		return nil, err
	}
	out := make([]Node, len(rows))
	for n, row := range rows {
		f := row.DatabaseFact
		out[n] = Node{
			ID: ID(f.ID), Name: f.Name, Role: RoleStandby, Workload: control.WorkloadID(f.WorkloadID),
			Container: (*execution.ContainerID)(f.ContainerID), Region: f.Region, Zone: f.Zone, Status: statuses[n],
		}
		switch {
		case row.IsPrimary:
			out[n].Role = RolePrimary
		case Role(row.ReportedRole) == RoleStandby && row.PeerConnected:
			out[n].Streaming, out[n].LagBytes = true, row.LagBytes
			if behind != nil {
				out[n].LagBytes = *behind
			}
		}
		if f.BlockVolumeID != nil {
			out[n].Volume = &Volume{SizeGiB: int(f.VolumeGib), TargetGiB: int(f.VolumeTargetGib)}
		}
	}
	return out, nil
}

type cluster struct {
	root    LockDatabaseRow
	primary ClusterNodesRow
	standby *ClusterNodesRow
}

func (d *Databases) cluster(ctx context.Context, q *Queries, root LockDatabaseRow) (cluster, error) {
	rows, err := q.ClusterNodes(ctx, ClusterNodesParams{ID: root.ID, SilentSeconds: compute.SilentAfter.Seconds()})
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
	if c.root.ResizeTo != nil {
		if next, done := c.resizeNext(); next != nil || done {
			return true
		}
	}
	if c.root.Replicas == 0 {
		return false
	}
	return c.unplaced() || c.primaryDown() && c.promotable() || c.sync() && c.standbyLost() || !c.readsFrom().ReadsHere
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
	// Again is zero when no failover waits for a host to miss a report.
	Again time.Time
}

// SettleClusters reads every database with a replica without a lock and
// takes a database's row lock only to change it, where it reads the
// database again.
func (d *Databases) SettleClusters(ctx context.Context, logger *slog.Logger) (ClusterPass, error) {
	var out ClusterPass
	var after uuid.UUID
	for ctx.Err() == nil {
		rows, err := d.queries.Clusters(ctx, ClustersParams{After: after, MaxRows: passBatch})
		if err != nil {
			return out, fmt.Errorf("read databases with replicas: %w", err)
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
			if at := time.Now().Add(wait); wait > 0 && (out.Again.IsZero() || at.Before(out.Again)) {
				out.Again = at
			}
		}
		if len(rows) < passBatch {
			break
		}
		after = rows[len(rows)-1].ID
	}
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
		for _, step := range []func(context.Context, pgx.Tx, *Queries, cluster) (bool, error){d.placeReplica, d.failOver, d.resize} {
			root, err := q.LockDatabase(ctx, LockDatabaseParams{WorkspaceID: root.WorkspaceID, ID: root.ID})
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("lock database: %w", err)
			}
			if c, err = d.cluster(ctx, q, root); err != nil {
				return err
			}
			did, err := step(ctx, tx, q, c)
			if err != nil {
				return err
			}
			settled = settled || did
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
	if c.root.Replicas == 0 {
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

func (d *Databases) promote(ctx context.Context, tx pgx.Tx, q *Queries, c cluster) error {
	to := c.standby
	_, err := q.SetPrimary(ctx, SetPrimaryParams{ID: c.root.ID, FromPrimaryID: c.primary.ID, PrimaryID: to.ID, Epoch: c.root.ClusterEpoch})
	if err != nil {
		return fmt.Errorf("promote node %s of database %s: %w", to.ID, c.root.ID, err)
	}
	if err := q.ForgetStreaming(ctx, c.root.ID); err != nil {
		return fmt.Errorf("forget what the nodes of database %s streamed: %w", c.root.ID, err)
	}
	for _, alias := range []string{c.root.Name, c.root.Name + readAliasSuffix} {
		if err := execution.RepointPodAlias(ctx, tx, c.workspace(), alias, to.WorkloadID); err != nil {
			return err
		}
	}
	return nil
}

func (c cluster) routeReads(ctx context.Context, tx pgx.Tx) (bool, error) {
	to := c.readsFrom()
	if c.root.Replicas == 0 || to.ReadsHere {
		return false, nil
	}
	return true, execution.RepointPodAlias(ctx, tx, c.workspace(), c.root.Name+readAliasSuffix, to.WorkloadID)
}

func (d *Databases) placeReplica(ctx context.Context, tx pgx.Tx, q *Queries, c cluster) (bool, error) {
	if !c.unplaced() {
		return false, nil
	}
	place := PlaceNodeParams{ID: c.standby.ID, Region: *c.primary.Region}
	if ReplicaZone(c.root.ReplicaZone) == ReplicaZoneDifferent {
		place.AvoidZone = c.primary.Zone
	} else {
		place.Zone = c.primary.Zone
	}
	if err := q.PlaceNode(ctx, place); err != nil {
		return false, fmt.Errorf("place the replica of database %s: %w", c.root.ID, err)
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
	return true, d.deployNode(ctx, tx, c, *next, size)
}

func (d *Databases) deployNode(ctx context.Context, tx pgx.Tx, c cluster, n ClusterNodesRow, size compute.DatabaseSize) error {
	e, err := engineAt(apitypes.DatabaseEngine(c.root.Engine), c.root.MajorVersion)
	if errors.Is(err, ErrNoEngineImage) {
		return &apitypes.Error{Code: apitypes.Unsupported, Message: engineGone(c.root.Engine, c.root.MajorVersion)}
	}
	if err != nil {
		return err
	}
	release, err := control.DeployDatabase(ctx, tx, c.workspace(), e.spec(n.WorkloadName, c.root.Name, size, Mode(c.root.Mode) == ModeDurable))
	if err != nil {
		return err
	}
	if n.active() {
		return nil
	}
	return control.SetDatabaseWorkload(ctx, tx, c.workspace(), release.Workload, control.WorkloadStopped)
}

type replica struct {
	root                uuid.UUID
	name                string
	engine              engine
	size                compute.DatabaseSize
	durable             bool
	volumeGiB           int32
	zone                ReplicaZone
	primaryWorkload     uuid.UUID
	primaryWorkloadName string
	password            string
}

func (d *Databases) addReplica(ctx context.Context, tx pgx.Tx, q *Queries, workspace identity.WorkspaceID, r replica) error {
	if len(r.name) > maxReplicatedName {
		return ErrNameTooLongForReplica
	}
	var volume *uuid.UUID
	if r.durable {
		created, err := d.storage.CreateBlockVolume(ctx, tx, workspace, storage.BlockVolumeSpec{
			SizeGiB: r.volumeGiB, IOPS: d.config.VolumeIOPS, Throughput: d.config.VolumeThroughput,
		})
		if err != nil {
			return err
		}
		volume = &created
	}
	workload := r.name + replicaSuffix
	if workload == r.primaryWorkloadName {
		workload = r.name
	}
	release, err := control.DeployDatabase(ctx, tx, workspace, r.engine.spec(workload, r.name, r.size, r.durable))
	if err != nil {
		return err
	}
	if err := control.SetDatabaseWorkload(ctx, tx, workspace, release.Workload, control.WorkloadStopped); err != nil {
		return err
	}
	_, err = q.InsertReplica(ctx, InsertReplicaParams{
		Name: r.name + replicaSuffix, WorkloadID: uuid.UUID(release.Workload), BlockVolumeID: volume, ReplicaOf: r.root,
	})
	if err != nil {
		return fmt.Errorf("insert the replica of database %s: %w", r.name, err)
	}
	if err := q.SetReplicas(ctx, SetReplicasParams{ID: r.root, Replicas: 1, ReplicaZone: string(r.zone)}); err != nil {
		return fmt.Errorf("record the replica of database %s: %w", r.name, err)
	}
	alias := r.name + readAliasSuffix
	read, err := hostOf(alias)
	if err != nil {
		return err
	}
	if err := execution.AllocatePodAlias(ctx, tx, workspace, alias, r.primaryWorkload); err != nil {
		return err
	}
	if err := d.secrets.SetDatabaseSecret(ctx, tx, workspace, ReadURLSecret(r.name), r.engine.url(read, r.password)); err != nil {
		return err
	}
	public, err := q.PublicAlias(ctx, PublicAliasParams{WorkspaceID: uuid.UUID(workspace), Alias: r.name})
	if err != nil {
		return fmt.Errorf("read whether database %s is public: %w", r.name, err)
	}
	if !public {
		return nil
	}
	_, outsideRead := outsides(r.name)
	return d.openPublic(ctx, tx, q, workspace, outsideRead, r.engine, r.password)
}

// removeReplica runs in the caller's transaction, under the database's row
// lock. The database's own row stays: when the replica's row is the
// primary, the two rows first exchange their workloads, volumes and hosts.
func (d *Databases) removeReplica(ctx context.Context, tx pgx.Tx, q *Queries, c cluster) error {
	gone := c.standby
	if gone == nil {
		return fmt.Errorf("database %s has no standby to remove", c.root.ID)
	}
	row := gone.ID
	if c.primary.ID != c.root.ID {
		row = c.primary.ID
	}
	if err := q.MarkDatabaseDeleted(ctx, row); err != nil {
		return fmt.Errorf("mark the replica deleted: %w", err)
	}
	if row == gone.ID {
		if c.sync() {
			if err := commitSync(ctx, q, c.root, SyncSolo); err != nil {
				return err
			}
		}
	} else if err := d.adoptPrimary(ctx, tx, q, c); err != nil {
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
	if err := d.deleteSecret(ctx, tx, c.workspace(), ReadURLSecret(c.root.Name)); err != nil {
		return err
	}
	_, outsideRead := outsides(c.root.Name)
	if err := d.closePublic(ctx, tx, c.workspace(), outsideRead); err != nil {
		return err
	}
	if !c.primary.ReadsHere {
		if err := execution.RepointPodAlias(ctx, tx, c.workspace(), c.root.Name+readAliasSuffix, c.primary.WorkloadID); err != nil {
			return err
		}
	}
	if err := q.SetReplicas(ctx, SetReplicasParams{ID: c.root.ID, Replicas: 0, ReplicaZone: c.root.ReplicaZone}); err != nil {
		return fmt.Errorf("record that database %s has no replica: %w", c.root.ID, err)
	}
	return nil
}

func (d *Databases) adoptPrimary(ctx context.Context, tx pgx.Tx, q *Queries, c cluster) error {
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
	if err := compute.ExchangeDatabaseHosts(ctx, tx, root, row); err != nil {
		return err
	}
	_, err := q.AdoptPrimary(ctx, AdoptPrimaryParams{ID: root, FromPrimaryID: row, Epoch: c.root.ClusterEpoch})
	if err != nil {
		return fmt.Errorf("make database %s its own primary: %w", root, err)
	}
	return nil
}
