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

func PublicURLSecret(name string) string { return secretStem(name) + "_PUBLIC_URL" }

func PublicReadURLSecret(name string) string { return secretStem(name) + "_RO_PUBLIC_URL" }

// A Postgres client names the host in its TLS handshake only when it asks
// for TLS, and a Valkey client only under the rediss scheme; the TCP edge
// routes by that name.
func (e engine) publicURL(host string, port int, password string) string {
	if e.name == apitypes.Postgres {
		return fmt.Sprintf("postgresql://postgres:%s@%s:%d/postgres?sslmode=require", password, host, port)
	}
	return fmt.Sprintf("rediss://:%s@%s:%d/0", password, host, port)
}

type outside struct {
	alias, secret string
	rival         string
}

func outsides(name string) (primary, read outside) {
	return outside{alias: name, secret: PublicURLSecret(name), rival: name + publicSuffix},
		outside{alias: readAlias(name), secret: PublicReadURLSecret(name), rival: readAlias(name) + publicSuffix}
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
// lock, so the addresses that answer and the secrets that name them change
// together.
func (d *Databases) setPublic(ctx context.Context, tx pgx.Tx, q *Queries, workspace identity.WorkspaceID, name string, e engine, password string, public bool, replicas int) error {
	if !public {
		return d.closeAllPublic(ctx, tx, workspace, name)
	}
	primary, read := outsides(name)
	if err := d.openPublic(ctx, tx, q, workspace, primary, e, password); err != nil {
		return err
	}
	if replicas == 0 {
		return nil
	}
	return d.openPublic(ctx, tx, q, workspace, read, e, password)
}

func (d *Databases) openPublic(ctx context.Context, tx pgx.Tx, q *Queries, workspace identity.WorkspaceID, a outside, e engine, password string) error {
	address, port, err := d.tcpEdge()
	if err != nil {
		return err
	}
	if _, err := q.LiveDatabaseNamed(ctx, LiveDatabaseNamedParams{WorkspaceID: uuid.UUID(workspace), Name: a.rival}); err == nil {
		return &apitypes.Error{Code: apitypes.Conflict, Message: fmt.Sprintf(
			"database %s of this workspace keeps its URL in the secret %s, which the public address needs", a.rival, a.secret)}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("read database name: %w", err)
	}
	id, err := execution.PublishPodAlias(ctx, tx, workspace, a.alias)
	if err != nil {
		return err
	}
	return d.secrets.SetDatabaseSecret(ctx, tx, workspace, a.secret, e.publicURL(address.Host(id, e.port), port, password))
}

func (d *Databases) closePublic(ctx context.Context, tx pgx.Tx, workspace identity.WorkspaceID, a outside) error {
	was, err := execution.UnpublishPodAlias(ctx, tx, workspace, a.alias)
	if err != nil || !was {
		return err
	}
	return d.deleteSecret(ctx, tx, workspace, a.secret)
}

func (d *Databases) closeAllPublic(ctx context.Context, tx pgx.Tx, workspace identity.WorkspaceID, name string) error {
	primary, read := outsides(name)
	for _, a := range []outside{primary, read} {
		if err := d.closePublic(ctx, tx, workspace, a); err != nil {
			return err
		}
	}
	return nil
}
