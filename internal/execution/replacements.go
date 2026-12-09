package execution

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

// ReceivingWorkload is a workload whose active release receives a secret.
type ReceivingWorkload struct {
	App  string
	Kind apitypes.WorkloadKind
	Name string
}

// ReplaceContainersReceiving drains, in tx, the starting and ready
// containers of the workspace's workloads whose active release receives one
// of names, so planning starts their replacements, which resolve the
// secrets anew. A draining container takes no more work and stops once its
// running attempts finish. It locks the containers in id order before it
// drains any.
func (e *Execution) ReplaceContainersReceiving(ctx context.Context, tx pgx.Tx, workspace identity.WorkspaceID, names []string) ([]ReceivingWorkload, error) {
	q := e.queries.WithTx(tx)
	rows, err := q.WorkloadsReceiving(ctx, WorkloadsReceivingParams{WorkspaceID: uuid.UUID(workspace), Names: names})
	if err != nil {
		return nil, fmt.Errorf("read the workloads that receive the secrets: %w", err)
	}
	out := make([]ReceivingWorkload, len(rows))
	releases := make([]uuid.UUID, len(rows))
	for n, row := range rows {
		out[n] = ReceivingWorkload{App: row.App, Kind: apitypes.WorkloadKind(row.Kind), Name: row.Name}
		releases[n] = row.ReleaseID
	}
	if len(releases) == 0 {
		return out, nil
	}
	locked, err := q.LockLiveContainersOfReleases(ctx, releases)
	if err != nil {
		return nil, fmt.Errorf("lock the containers that receive the secrets: %w", err)
	}
	drained, err := q.DrainLockedContainers(ctx, locked)
	if err != nil {
		return nil, fmt.Errorf("drain the containers that receive the secrets: %w", err)
	}
	hosts := make([]string, 0, len(drained))
	for _, c := range drained {
		if c.HostID != nil {
			hosts = append(hosts, c.HostID.String())
		}
	}
	if err := database.NotifyAll(ctx, tx, database.ChannelHost, hosts); err != nil {
		return nil, err
	}
	return out, database.NotifyAll(ctx, tx, database.ChannelExecution, uuidStrings(releases))
}
