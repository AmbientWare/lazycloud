package identity

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/notifications"
)

// ChannelWorkspace wakes workspace deletion; the payload is the workspace
// id.
const ChannelWorkspace database.Channel = "lc_workspace"

// PlaceWorkspace returns, in the transaction creating a workspace, the
// AWS account connection it is created in, holding that connection's
// state until the transaction ends.
type PlaceWorkspace func(ctx context.Context, tx pgx.Tx) (uuid.UUID, error)

// CreateOwnedWorkspace creates a workspace owned by the caller, in the
// AWS account connection place returns, or on platform compute when place
// is nil. Any account may, with an account credential, up to the number of
// workspaces its plan allows.
func (i *Identity) CreateOwnedWorkspace(ctx context.Context, p Principal, name string, place PlaceWorkspace) (Workspace, error) {
	if err := p.RequireAccount("create workspaces"); err != nil {
		return Workspace{}, err
	}
	var ws Workspace
	err := pgx.BeginFunc(ctx, i.pool, func(tx pgx.Tx) error {
		var connection uuid.UUID
		if place != nil {
			var err error
			if connection, err = place(ctx, tx); err != nil {
				return err
			}
		}
		var err error
		ws, err = addWorkspace(ctx, tx, name, p.User)
		if err != nil || place == nil {
			return err
		}
		if err := i.queries.WithTx(tx).SetWorkspaceConnection(ctx, SetWorkspaceConnectionParams{ID: uuid.UUID(ws.ID), ConnectionID: &connection}); err != nil {
			return fmt.Errorf("place workspace: %w", err)
		}
		return nil
	})
	if err != nil {
		return Workspace{}, fmt.Errorf("create workspace: %w", err)
	}
	return ws, nil
}

// RenameWorkspace renames a workspace the caller may act in. Any member may
// rename.
func (i *Identity) RenameWorkspace(ctx context.Context, p Principal, name, newName string) (Workspace, error) {
	ws, err := i.AuthorizeWorkspaceRole(ctx, p, name, RoleMember)
	if err != nil {
		return Workspace{}, err
	}
	if newName == ws.Name {
		return ws, nil
	}
	row, err := i.queries.RenameWorkspace(ctx, RenameWorkspaceParams{Name: newName, ID: uuid.UUID(ws.ID)})
	if database.IsUniqueViolation(err) {
		return Workspace{}, &apitypes.Error{Code: apitypes.Conflict, Message: fmt.Sprintf("workspace name %s is already in use", newName)}
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return Workspace{}, errWorkspaceDeleting(ws.Name)
	}
	if err != nil {
		return Workspace{}, fmt.Errorf("rename workspace: %w", err)
	}
	ws.Name, ws.State = row.Name, WorkspaceState(row.State)
	return ws, nil
}

// DeleteWorkspace begins deleting a workspace, or resumes a deletion that
// has not finished. In one transaction the workspace becomes deleting, its
// restricted tokens are revoked and its invitations and their unsent
// emails are withdrawn; from then on every request to it is refused. The
// scheduler finishes the deletion. Its owner deletes it, with an account
// credential, and keeps one active workspace; a platform administrator
// deletes any workspace but the platform's last active one.
func (i *Identity) DeleteWorkspace(ctx context.Context, p Principal, name string) (Workspace, error) {
	if err := p.RequireAccount("delete workspaces"); err != nil {
		return Workspace{}, err
	}
	ws, err := i.reachWorkspace(ctx, p, name)
	if err != nil {
		return Workspace{}, err
	}
	var ownedBy *uuid.UUID
	switch {
	case ws.Role == RoleOwner:
		ownedBy = new(uuid.UUID(p.User))
	case !p.IsAdmin:
		return Workspace{}, &apitypes.Error{Code: apitypes.Forbidden, Message: "only its owner deletes a workspace"}
	}
	err = pgx.BeginFunc(ctx, i.pool, func(tx pgx.Tx) error {
		q := i.queries.WithTx(tx)
		if err := q.LockWorkspacesForDeletion(ctx); err != nil {
			return fmt.Errorf("lock workspace deletion: %w", err)
		}
		row, err := q.LockWorkspace(ctx, uuid.UUID(ws.ID))
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("lock workspace: %w", err)
		}
		ws.Name, ws.State = row.Name, WorkspaceState(row.State)
		if ws.State == WorkspaceDeleting {
			return database.Notify(ctx, tx, ChannelWorkspace, ws.ID.String())
		}
		others, err := q.CountOtherActiveWorkspaces(ctx, CountOtherActiveWorkspacesParams{ID: row.ID, OwnedBy: ownedBy})
		if err != nil {
			return fmt.Errorf("count active workspaces: %w", err)
		}
		if others == 0 {
			return &apitypes.Error{Code: apitypes.Conflict, Message: "the last workspace cannot be deleted"}
		}
		if _, err := q.MarkWorkspaceDeleting(ctx, row.ID); err != nil {
			return fmt.Errorf("mark workspace deleting: %w", err)
		}
		ws.State = WorkspaceDeleting
		if err := q.RevokeWorkspaceTokens(ctx, &row.ID); err != nil {
			return fmt.Errorf("revoke workspace tokens: %w", err)
		}
		messages, err := q.DeleteWorkspaceInvitations(ctx, row.ID)
		if err != nil {
			return fmt.Errorf("delete invitations: %w", err)
		}
		if err := notifications.Discard(ctx, tx, messageIDs(messages)); err != nil {
			return err
		}
		if err := database.Notify(ctx, tx, ChannelAccess, ws.ID.String()); err != nil {
			return err
		}
		return database.Notify(ctx, tx, ChannelWorkspace, ws.ID.String())
	})
	if err != nil {
		return Workspace{}, fmt.Errorf("delete workspace %s: %w", name, err)
	}
	return ws, nil
}

func messageIDs(ids []*uuid.UUID) []notifications.MessageID {
	out := make([]notifications.MessageID, 0, len(ids))
	for _, id := range ids {
		if id != nil {
			out = append(out, notifications.MessageID(*id))
		}
	}
	return out
}

// GetWorkspace returns a workspace p may reach, in any state, so a deleting
// workspace can be shown and its deletion resumed.
func (i *Identity) GetWorkspace(ctx context.Context, p Principal, name string) (Workspace, error) {
	return i.reachWorkspace(ctx, p, name)
}

// DeletingWorkspace is a workspace whose deletion has not finished.
type DeletingWorkspace struct {
	ID          WorkspaceID
	Name        string
	RequestedAt time.Time
}

// DeletingWorkspaces returns up to limit workspaces being deleted, oldest
// request first.
func (i *Identity) DeletingWorkspaces(ctx context.Context, limit int) ([]DeletingWorkspace, error) {
	rows, err := i.queries.DeletingWorkspaces(ctx, arith.ClampInt32(limit))
	if err != nil {
		return nil, fmt.Errorf("list deleting workspaces: %w", err)
	}
	out := make([]DeletingWorkspace, len(rows))
	for n, row := range rows {
		out[n] = DeletingWorkspace{ID: WorkspaceID(row.ID), Name: row.Name, RequestedAt: row.DeletionRequestedAt}
	}
	return out, nil
}

// FinishWorkspaceDeletion removes a deleting workspace and, by cascade,
// every row it owns, and reports whether it did. The caller first stops its
// containers and deletes its objects. A container that became live since
// then keeps the workspace for a later pass, so no running container loses
// its row. Finishing twice is harmless.
func (i *Identity) FinishWorkspaceDeletion(ctx context.Context, id WorkspaceID) (bool, error) {
	removed := false
	err := pgx.BeginFunc(ctx, i.pool, func(tx pgx.Tx) error {
		q := i.queries.WithTx(tx)
		if _, err := q.LockDeletingWorkspace(ctx, uuid.UUID(id)); errors.Is(err, pgx.ErrNoRows) {
			return nil
		} else if err != nil {
			return fmt.Errorf("lock workspace: %w", err)
		}
		deleted, err := q.DeleteDeletingWorkspace(ctx, uuid.UUID(id))
		if err != nil {
			return fmt.Errorf("delete workspace: %w", err)
		}
		removed = deleted > 0
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("remove workspace %s: %w", id, err)
	}
	return removed, nil
}
