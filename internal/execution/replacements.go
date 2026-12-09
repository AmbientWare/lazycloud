package execution

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/database"
)

func (e *Execution) ReplaceContainersOfReleases(ctx context.Context, tx pgx.Tx, releases []uuid.UUID) error {
	if len(releases) == 0 {
		return nil
	}
	q := e.queries.WithTx(tx)
	locked, err := q.LockLiveContainersOfReleases(ctx, releases)
	if err != nil {
		return fmt.Errorf("lock the containers of the releases: %w", err)
	}
	drained, err := q.DrainLockedContainers(ctx, locked)
	if err != nil {
		return fmt.Errorf("drain the containers of the releases: %w", err)
	}
	hosts := make([]string, 0, len(drained))
	for _, c := range drained {
		if c.HostID != nil {
			hosts = append(hosts, c.HostID.String())
		}
	}
	if err := database.NotifyAll(ctx, tx, database.ChannelHost, hosts); err != nil {
		return err
	}
	return database.NotifyAll(ctx, tx, database.ChannelExecution, uuidStrings(releases))
}
