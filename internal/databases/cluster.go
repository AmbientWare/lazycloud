package databases

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/control"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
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

const readAliasSuffix = "-ro"

func aloneSync(engine apitypes.DatabaseEngine) *SyncState {
	if engine != apitypes.Postgres {
		return nil
	}
	return new(SyncSolo)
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
	for n, row := range rows {
		facts[n] = row.DatabaseFact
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
		if row.IsPrimary {
			out[n].Role = RolePrimary
		}
		if f.BlockVolumeID != nil {
			out[n].Volume = &Volume{SizeGiB: int(f.VolumeGib), TargetGiB: int(f.VolumeTargetGib)}
		}
	}
	return out, nil
}
