package databases

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/edge"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

const publicSuffix = "-public"

var ErrNoPublicAddress error = &apitypes.Error{
	Code: apitypes.Unsupported, Message: "this server has no TCP address to give a database a public one",
}

func (d *Databases) tcpEdge() (edge.TCPAddress, int, error) {
	if d.config.Public == nil {
		return edge.TCPAddress{}, 0, ErrNoPublicAddress
	}
	port, ok := d.config.Public.Port()
	if !ok {
		return edge.TCPAddress{}, 0, ErrNoPublicAddress
	}
	return *d.config.Public, port, nil
}

// setPublic runs in the caller's transaction, under the database's row
// lock, and the caller projects the secrets that name the addresses in it.
// A database whose name ends in -public keeps its URL in the secret another
// database's public URL would take, so such a database refuses the other
// its public address.
func (d *Databases) setPublic(ctx context.Context, tx pgx.Tx, q *Queries, workspace identity.WorkspaceID, name string, public bool, replicas int) error {
	aliases := []string{name, readAlias(name)}
	if !public {
		for _, alias := range aliases {
			if err := execution.UnpublishPodAlias(ctx, tx, workspace, alias); err != nil {
				return err
			}
		}
		return nil
	}
	if replicas == 0 {
		aliases = aliases[:1]
	}
	for _, alias := range aliases {
		if err := d.openPublic(ctx, tx, q, workspace, alias); err != nil {
			return err
		}
	}
	return nil
}

func (d *Databases) openPublic(ctx context.Context, tx pgx.Tx, q *Queries, workspace identity.WorkspaceID, alias string) error {
	if _, _, err := d.tcpEdge(); err != nil {
		return err
	}
	rival := alias + publicSuffix
	if _, err := q.LiveDatabaseNamed(ctx, LiveDatabaseNamedParams{WorkspaceID: uuid.UUID(workspace), Name: rival}); err == nil {
		return &apitypes.Error{Code: apitypes.Conflict, Message: fmt.Sprintf(
			"database %s of this workspace keeps its URL in a secret the public address of %s needs", rival, alias)}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("read database name: %w", err)
	}
	_, err := execution.PublishPodAlias(ctx, tx, workspace, alias)
	return err
}
