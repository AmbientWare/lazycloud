package databases

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/execution"
)

var ErrNotNode = errors.New("the container is not a database node on this host")

type NodeDirective struct {
	Epoch              int64
	Role               Role
	Sync               bool
	Standby            bool
	PrimaryHost        string
	PrimaryPort        int
	CredentialsVersion int64
}

type NodeReport struct {
	Sequence                          uint64
	Held                              *NodeDirective
	Role                              *Role
	PeerConnected                     bool
	PeerSync                          bool
	LagBytes                          int64
	Rebuild                           bool
	CredentialsApplied                int64
	CredentialsFailed                 []string
	VolumeUsedBytes, VolumeTotalBytes int64
	MemoryUsedBytes                   *int64
}

type NodeCredential struct {
	ID       uuid.UUID
	Username string
	Access   Access
	Verifier string
}

type NodeSecrets struct {
	EnginePassword, ReplicationPassword string
	Credentials                         []NodeCredential
}

type NodeOrders struct {
	Database  ID
	Directive NodeDirective
	Secrets   NodeSecrets
	Rebuild   bool
}

func (d *Databases) containerNode(ctx context.Context, q *Queries, host compute.HostID, container execution.ContainerID) (ContainerNodeRow, error) {
	row, err := q.ContainerNode(ctx, ContainerNodeParams{
		ContainerID: uuid.UUID(container), HostID: host.Ref(), SyncLagBytes: d.config.SyncLagBytes,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return ContainerNodeRow{}, ErrNotNode
	}
	if err != nil {
		return ContainerNodeRow{}, fmt.Errorf("read database node: %w", err)
	}
	return row, nil
}

func (d *Databases) orders(ctx context.Context, q *Queries, row ContainerNodeRow) (NodeOrders, error) {
	e, err := engineNamed(apitypes.DatabaseEngine(row.Engine))
	if err != nil {
		return NodeOrders{}, err
	}
	primary, err := hostOf(row.Name)
	if err != nil {
		return NodeOrders{}, err
	}
	directive := NodeDirective{
		Epoch: row.ClusterEpoch, Role: RoleStandby, PrimaryHost: primary, PrimaryPort: e.port, CredentialsVersion: row.CredentialsVersion,
	}
	if row.ID == row.PrimaryID {
		directive.Role = RolePrimary
		directive.Standby = row.HighAvailability
		directive.Sync = row.HighAvailability && row.SyncState != nil &&
			(SyncState(*row.SyncState) == SyncSync || row.StandbyCaughtUp)
	}
	held, err := d.nodeSecrets(ctx, q, row.RootID, e)
	if err != nil {
		return NodeOrders{}, err
	}
	return NodeOrders{Database: ID(row.RootID), Directive: directive, Secrets: held}, nil
}

func (d *Databases) NodeDirective(ctx context.Context, host compute.HostID, container execution.ContainerID) (NodeOrders, error) {
	row, err := d.containerNode(ctx, d.queries, host, container)
	if err != nil {
		return NodeOrders{}, err
	}
	return d.orders(ctx, d.queries, row)
}

// ReportNode's transaction holds the database's row lock, so a report, a
// failover and a change by the user each see the cluster the one before
// left. Under it the report alone may move the cluster between committing
// alone and requiring the standby, and only when it comes from the node
// that is primary and holds the directive of the current epoch. A standby's
// request to rebuild counts under the same lock and only while it holds the
// directive of the current epoch: either a failover made the node primary
// first and the request is refused, or the failover that follows finds a
// node that has not streamed.
func (d *Databases) ReportNode(ctx context.Context, host compute.HostID, container execution.ContainerID, report NodeReport) (NodeOrders, error) {
	var out NodeOrders
	err := pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		q := d.queries.WithTx(tx)
		at, err := d.containerNode(ctx, q, host, container)
		if err != nil {
			return err
		}
		root, err := q.LockDatabase(ctx, LockDatabaseParams{WorkspaceID: at.WorkspaceID, ID: at.RootID})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotNode
		}
		if err != nil {
			return fmt.Errorf("lock database: %w", err)
		}
		before, err := d.containerNode(ctx, q, host, container)
		if err != nil {
			return err
		}
		noted, changed, rebuilds, err := d.keepReport(ctx, q, before, container, report)
		if err != nil {
			return err
		}
		if noted {
			if err := d.restartReceivers(ctx, tx, q, root); err != nil {
				return err
			}
		}
		if noted && root.HighAvailability {
			judged, err := d.judgeReport(ctx, tx, q, root, before, report)
			if err != nil {
				return err
			}
			changed = changed || judged
		}
		after, err := d.containerNode(ctx, q, host, container)
		if err != nil {
			return err
		}
		if out, err = d.orders(ctx, q, after); err != nil {
			return err
		}
		out.Rebuild = rebuilds
		if changed || after.StandbyCaughtUp != before.StandbyCaughtUp {
			return database.Notify(ctx, tx, Channel, root.ID.String())
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrNotNode) {
			return NodeOrders{}, ErrNotNode
		}
		return NodeOrders{}, fmt.Errorf("report database node %s: %w", uuid.UUID(container), err)
	}
	return out, nil
}

func (d *Databases) keepReport(ctx context.Context, q *Queries, node ContainerNodeRow, container execution.ContainerID, report NodeReport) (noted, turned, rebuilds bool, err error) {
	sequence := int64(min(report.Sequence, math.MaxInt64))
	role := ""
	if report.Role != nil {
		role = string(*report.Role)
	}
	standby := node.ID != node.PrimaryID
	held := report.Held
	rebuilds = report.Rebuild && standby && held != nil && held.Role == RoleStandby && held.Epoch == node.ClusterEpoch
	kept, err := q.NodeReport(ctx, node.ID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		turned = true
	case err != nil:
		return false, false, false, fmt.Errorf("read the node's last report: %w", err)
	case kept.ContainerID == uuid.UUID(container) && kept.Sequence >= sequence:
		return false, false, false, nil
	case bytes.Compare(kept.ContainerID[:], container[:]) > 0:
		return false, false, false, nil
	default:
		turned = kept.ContainerID != uuid.UUID(container) || kept.Role != role || kept.PeerConnected != report.PeerConnected ||
			(rebuilds && kept.Streamed)
	}
	params := StoreNodeReportParams{
		DatabaseID: node.ID, ContainerID: uuid.UUID(container), Sequence: sequence, Role: (*string)(report.Role),
		PeerConnected: report.PeerConnected, PeerSync: report.PeerSync, LagBytes: report.LagBytes, Rebuilds: rebuilds,
		CredentialsApplied: report.CredentialsApplied, CredentialsFailed: report.CredentialsFailed,
		VolumeUsedBytes: report.VolumeUsedBytes, VolumeTotalBytes: report.VolumeTotalBytes, MemoryUsedBytes: report.MemoryUsedBytes,
	}
	if params.CredentialsFailed == nil {
		params.CredentialsFailed = []string{}
	}
	if standby && !rebuilds && report.Role != nil && *report.Role == RoleStandby && report.PeerConnected {
		params.StreamedFrom = &node.PrimaryID
	}
	if err := q.StoreNodeReport(ctx, params); err != nil {
		return false, false, false, fmt.Errorf("store the node's report: %w", err)
	}
	return true, turned, rebuilds, nil
}

func (d *Databases) judgeReport(ctx context.Context, tx pgx.Tx, q *Queries, root LockDatabaseRow, node ContainerNodeRow, report NodeReport) (bool, error) {
	changed := false
	held := report.Held
	primary := node.ID == root.PrimaryID && report.Role != nil && *report.Role == RolePrimary &&
		held != nil && held.Role == RolePrimary && held.Epoch == root.ClusterEpoch
	if primary && root.SyncState != nil {
		var to SyncState
		switch state := SyncState(*root.SyncState); {
		case state == SyncSync && !report.PeerConnected:
			to = SyncSolo
		case state == SyncSolo && held.Sync && report.PeerSync:
			to = SyncSync
		}
		if to != "" {
			if err := commitSync(ctx, q, root, to); err != nil {
				return false, err
			}
			changed = true
		}
	}
	c, err := d.cluster(ctx, q, root)
	if err != nil {
		return false, err
	}
	moved, err := c.routeReads(ctx, tx)
	if err != nil {
		return false, err
	}
	return changed || moved, nil
}

// commitSync is fenced on the node that is primary and on the epoch root
// was read at, so a change decided on an older cluster is refused.
func commitSync(ctx context.Context, q *Queries, root LockDatabaseRow, to SyncState) error {
	_, err := q.SetSyncState(ctx, SetSyncStateParams{ID: root.ID, PrimaryID: root.PrimaryID, Epoch: root.ClusterEpoch, SyncState: string(to)})
	if err != nil {
		return fmt.Errorf("set database %s to %s: %w", root.ID, to, err)
	}
	return nil
}
