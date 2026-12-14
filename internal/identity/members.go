package identity

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

// Member is one membership of a workspace.
type Member struct {
	User        UserID
	DisplayName string
	Email       string
	Role        Role
	// Apps names the apps a viewer may use. Every other role reaches all
	// apps and leaves it empty.
	Apps      []string
	CreatedAt time.Time
}

const maxViewerApps = 500

// ListMembers lists a workspace's members, owner first. Any member may; a
// viewer may not.
func (i *Identity) ListMembers(ctx context.Context, p Principal, workspace string) ([]Member, error) {
	ws, err := i.AuthorizeWorkspaceRole(ctx, p, workspace, RoleMember)
	if err != nil {
		return nil, err
	}
	rows, err := i.queries.ListMembers(ctx, uuid.UUID(ws.ID))
	if err != nil {
		return nil, fmt.Errorf("list members: %w", err)
	}
	out := make([]Member, len(rows))
	for n, row := range rows {
		out[n] = Member{
			User: UserID(row.UserID), DisplayName: row.DisplayName, Email: pick.Value(row.Email),
			Role: Role(row.Role), Apps: row.Apps, CreatedAt: row.CreatedAt,
		}
	}
	return out, nil
}

func offerable(role Role) bool {
	return role == RoleAdministrator || role == RoleMember || role == RoleViewer
}

// SetMemberRole makes a member an administrator, a member or a viewer. It
// takes an administrator; the owner's role never changes. A new viewer
// starts with no apps, and a viewer raised to another role loses the list.
func (i *Identity) SetMemberRole(ctx context.Context, p Principal, workspace string, user UserID, role Role) (Member, error) {
	if !offerable(role) {
		return Member{}, apitypes.Invalid("a workspace has exactly one owner; choose administrator, member or viewer")
	}
	ws, err := i.AuthorizeWorkspaceRole(ctx, p, workspace, RoleAdministrator)
	if err != nil {
		return Member{}, err
	}
	var member Member
	err = i.changeMember(ctx, ws.ID, user, func(q *Queries, current LockMemberRow) error {
		if Role(current.Role) == RoleOwner {
			return &apitypes.Error{Code: apitypes.Conflict, Message: "the workspace owner's role cannot be changed"}
		}
		member = Member{
			User: user, DisplayName: current.DisplayName, Email: pick.Value(current.Email), Role: role, CreatedAt: current.CreatedAt,
		}
		if Role(current.Role) == role {
			return nil
		}
		if err := q.SetMemberRole(ctx, SetMemberRoleParams{Role: string(role), WorkspaceID: uuid.UUID(ws.ID), UserID: uuid.UUID(user)}); err != nil {
			return fmt.Errorf("set member role: %w", err)
		}
		return keepViewerApps(ctx, q, ws.ID, user, nil)
	})
	return member, err
}

// keepViewerApps removes the viewer's apps outside keep.
func keepViewerApps(ctx context.Context, q *Queries, ws WorkspaceID, user UserID, keep []uuid.UUID) error {
	if err := q.DeleteViewerApps(ctx, DeleteViewerAppsParams{WorkspaceID: uuid.UUID(ws), UserID: uuid.UUID(user), Keep: pick.NonNil(keep)}); err != nil {
		return fmt.Errorf("remove viewer apps: %w", err)
	}
	return nil
}

// SetViewerApps replaces the apps a viewer may use. It takes an
// administrator, like every other change to who reaches the workspace.
func (i *Identity) SetViewerApps(ctx context.Context, p Principal, workspace string, user UserID, apps []string) (Member, error) {
	ws, err := i.AuthorizeWorkspaceRole(ctx, p, workspace, RoleAdministrator)
	if err != nil {
		return Member{}, err
	}
	var member Member
	err = i.changeMember(ctx, ws.ID, user, func(q *Queries, current LockMemberRow) error {
		if Role(current.Role) != RoleViewer {
			return &apitypes.Error{Code: apitypes.Conflict, Message: "only a viewer is held to chosen apps; every other role reaches all of them"}
		}
		ids, names, err := liveApps(ctx, q, ws.ID, apps)
		if err != nil {
			return err
		}
		if err := keepViewerApps(ctx, q, ws.ID, user, ids); err != nil {
			return err
		}
		if err := q.InsertViewerApps(ctx, InsertViewerAppsParams{WorkspaceID: uuid.UUID(ws.ID), UserID: uuid.UUID(user), AppIds: ids}); err != nil {
			return fmt.Errorf("add viewer apps: %w", err)
		}
		member = Member{
			User: user, DisplayName: current.DisplayName, Email: pick.Value(current.Email), Role: RoleViewer,
			Apps: names, CreatedAt: current.CreatedAt,
		}
		return nil
	})
	return member, err
}

func liveApps(ctx context.Context, q *Queries, ws WorkspaceID, apps []string) ([]uuid.UUID, []string, error) {
	wanted := slices.Compact(slices.Sorted(slices.Values(apps)))
	if len(wanted) > maxViewerApps {
		return nil, nil, apitypes.Invalid("a viewer is given at most %d apps", maxViewerApps)
	}
	rows, err := q.AppsByName(ctx, AppsByNameParams{WorkspaceID: uuid.UUID(ws), Names: wanted})
	if err != nil {
		return nil, nil, fmt.Errorf("read apps: %w", err)
	}
	ids, names := make([]uuid.UUID, len(rows)), make([]string, len(rows))
	for n, row := range rows {
		ids[n], names[n] = row.ID, row.Name
	}
	for _, name := range wanted {
		if !slices.Contains(names, name) {
			return nil, nil, apitypes.Invalid("this workspace has no app named %s", name)
		}
	}
	return ids, names, nil
}

// RemoveMember takes user out of the workspace. Removing someone else takes
// an administrator; removing yourself is leaving, which a viewer may too.
// The owner can do neither.
func (i *Identity) RemoveMember(ctx context.Context, p Principal, workspace string, user UserID) error {
	leaving := user == p.User
	required := RoleAdministrator
	if leaving {
		required = RoleViewer
	}
	ws, err := i.AuthorizeWorkspaceRole(ctx, p, workspace, required)
	if err != nil {
		return err
	}
	return i.changeMember(ctx, ws.ID, user, func(q *Queries, current LockMemberRow) error {
		if Role(current.Role) == RoleOwner {
			if leaving {
				return &apitypes.Error{Code: apitypes.Conflict, Message: "the workspace owner cannot leave it"}
			}
			return &apitypes.Error{Code: apitypes.Conflict, Message: "the workspace owner cannot be removed"}
		}
		if err := q.DeleteMember(ctx, DeleteMemberParams{WorkspaceID: uuid.UUID(ws.ID), UserID: uuid.UUID(user)}); err != nil {
			return fmt.Errorf("remove member: %w", err)
		}
		return nil
	})
}

func (i *Identity) changeMember(ctx context.Context, ws WorkspaceID, user UserID, change func(*Queries, LockMemberRow) error) error {
	err := pgx.BeginFunc(ctx, i.pool, func(tx pgx.Tx) error {
		q := i.queries.WithTx(tx)
		if err := lockWorkspaceActive(ctx, q, ws); err != nil {
			return err
		}
		current, err := q.LockMember(ctx, LockMemberParams{WorkspaceID: uuid.UUID(ws), UserID: uuid.UUID(user)})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("lock member: %w", err)
		}
		if err := change(q, current); err != nil {
			return err
		}
		return database.Notify(ctx, tx, ChannelAccess, user.String())
	})
	if err != nil {
		return fmt.Errorf("change member %s: %w", user, err)
	}
	return nil
}
