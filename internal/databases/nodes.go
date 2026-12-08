package databases

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/execution"
)

type Role string

const (
	RolePrimary Role = "primary"
	RoleStandby Role = "standby"
)

// ErrNotNode refuses a report from a container that is not the calling
// host's live container of a database.
var ErrNotNode = errors.New("the container is not a database node on this host")

// NodeDirective is what a node's engine must run as.
type NodeDirective struct {
	Epoch int64
	Role  Role
	// Sync makes a Postgres primary require its standby for every commit.
	Sync        bool
	PrimaryHost string
	PrimaryPort int
}

// NodeReport is what a node's supervisor saw of its engine.
type NodeReport struct {
	// Sequence grows with every report of one container.
	Sequence uint64
	// Held is the directive the node last received, nil before the first.
	Held *NodeDirective
	// Role is nil while the engine does not answer.
	Role          *Role
	PeerConnected bool
	PeerSync      bool
	LagBytes      int64
}

// Node is a node's directive and the database whose Channel notification
// announces a change of it.
type Node struct {
	Database  ID
	Directive NodeDirective
}

// ReportNode takes the report of the database node that container is on
// host and returns the node's directive. A database has one node, which is
// its primary and waits for no standby, so nothing of the report decides
// anything yet and none of it is kept.
func (d *Databases) ReportNode(ctx context.Context, host compute.HostID, container execution.ContainerID, _ NodeReport) (Node, error) {
	return d.NodeDirective(ctx, host, container)
}

// NodeDirective reads the directive of the database node that container is
// on host: ErrNotNode when the host runs no such live container.
func (d *Databases) NodeDirective(ctx context.Context, host compute.HostID, container execution.ContainerID) (Node, error) {
	row, err := d.queries.ContainerNode(ctx, ContainerNodeParams{ContainerID: uuid.UUID(container), HostID: host.Ref()})
	if errors.Is(err, pgx.ErrNoRows) {
		return Node{}, ErrNotNode
	}
	if err != nil {
		return Node{}, fmt.Errorf("read database node: %w", err)
	}
	e, err := engineNamed(apitypes.DatabaseEngine(row.Engine))
	if err != nil {
		return Node{}, err
	}
	primary, err := hostOf(row.Name)
	if err != nil {
		return Node{}, err
	}
	return Node{Database: ID(row.ID), Directive: NodeDirective{Role: RolePrimary, PrimaryHost: primary, PrimaryPort: e.port}}, nil
}
