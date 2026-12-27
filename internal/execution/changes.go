package execution

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/pick"
	"github.com/AmbientWare/lazycloud/internal/storage"
)

type ChangesCommand struct {
	Container ContainerID
	Workspace identity.WorkspaceID
	Source    storage.Digest
	Changes   storage.Digest
	Runtime   apitypes.Runtime
}

// PreviewChanged applies the changes tx recorded for a preview's release: the
// hosts of its containers are told, and one that failed starts again at once.
// It locks no container, since a container's report locks the preview after
// it.
func PreviewChanged(ctx context.Context, tx pgx.Tx, release uuid.UUID) error {
	q := New(tx)
	hosts, err := q.HostsOfRelease(ctx, release)
	if err != nil {
		return fmt.Errorf("list the preview's hosts: %w", err)
	}
	if err := database.NotifyAll(ctx, tx, database.ChannelHost, uuidStrings(hosts)); err != nil {
		return err
	}
	if err := q.ResetStartFailures(ctx, release); err != nil {
		return fmt.Errorf("reset start failures: %w", err)
	}
	return database.Notify(ctx, tx, database.ChannelExecution, release.String())
}

func (e *Execution) changesCommands(ctx context.Context, host compute.HostID, out *HostCommands) error {
	rows, err := e.queries.ContainersToChangeOnHost(ctx, host.Ref())
	if err != nil {
		return fmt.Errorf("list containers without their preview's changes: %w", err)
	}
	for _, row := range rows {
		out.Changes = append(out.Changes, ChangesCommand{
			Container: ContainerID(row.ID), Workspace: identity.WorkspaceID(row.WorkspaceID),
			Source: storage.Digest(row.SourceSha256), Changes: storage.Digest(row.ChangesSha256), Runtime: pick.Value(row.Spec.Runtime),
		})
	}
	return nil
}

func recordChanges(ctx context.Context, tx pgx.Tx, row LockContainerRow, report ContainerReport) error {
	becameReady := report.Phase == ReportReady && ContainerState(row.State) == ContainerStarting
	if row.buildContainer() || !becameReady && bytes.Equal(row.ChangesSha256, digestBytes(report.Changes)) {
		return nil
	}
	due, err := New(tx).RecordContainerChanges(ctx, RecordContainerChangesParams{
		ID: row.ID, ReleaseID: *row.ReleaseID, Changes: digestBytes(report.Changes),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("record the changes the container holds: %w", err)
	}
	if due {
		return database.Notify(ctx, tx, database.ChannelHost, row.HostID.String())
	}
	return database.Notify(ctx, tx, database.ChannelClaim, row.ReleaseID.String())
}

func digestBytes(d *storage.Digest) []byte {
	if d == nil {
		return nil
	}
	return d[:]
}
