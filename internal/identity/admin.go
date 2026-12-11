package identity

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

// PlatformRole is an account's standing on the platform.
type PlatformRole string

const (
	// PlatformAdministrator reaches every workspace and manages accounts.
	PlatformAdministrator PlatformRole = "administrator"
	// PlatformMember reaches the workspaces it is a member of.
	PlatformMember PlatformRole = "member"
)

func (r PlatformRole) isAdmin() (bool, error) {
	switch r {
	case PlatformAdministrator:
		return true, nil
	case PlatformMember:
		return false, nil
	}
	return false, apitypes.Invalid("unknown platform role %q", r)
}

// UserStatus says whether an account may sign in.
type UserStatus string

const (
	// UserActive signs in and authenticates.
	UserActive UserStatus = "active"
	// UserDisabled cannot sign in, and its credentials were ended when it
	// was disabled. Running work is not stopped.
	UserDisabled UserStatus = "disabled"
)

func (s UserStatus) check() error {
	switch s {
	case UserActive, UserDisabled:
		return nil
	}
	return apitypes.Invalid("unknown account status %q", s)
}

// SetUserRole grants or withdraws platform administration.
func (i *Identity) SetUserRole(ctx context.Context, p Principal, target UserID, role PlatformRole) (User, error) {
	admin, err := role.isAdmin()
	if err != nil {
		return User{}, err
	}
	return i.administerAnother(ctx, p, target, func(q *Queries) error {
		if err := q.SetUserAdmin(ctx, SetUserAdminParams{IsAdmin: admin, ID: uuid.UUID(target)}); err != nil {
			return fmt.Errorf("set role: %w", err)
		}
		return nil
	})
}

// SetUserStatus enables or disables an account. Disabling ends its
// credentials in the same transaction: its API tokens are revoked, its
// browser sessions deleted and its approved, uncollected device codes
// expired, so enabling it again restores none of them. Its running work is
// not stopped.
func (i *Identity) SetUserStatus(ctx context.Context, p Principal, target UserID, status UserStatus) (User, error) {
	if err := status.check(); err != nil {
		return User{}, err
	}
	return i.administerAnother(ctx, p, target, func(q *Queries) error {
		id := uuid.UUID(target)
		if err := q.SetUserStatus(ctx, SetUserStatusParams{Status: string(status), ID: id}); err != nil {
			return fmt.Errorf("set status: %w", err)
		}
		if status != UserDisabled {
			return nil
		}
		if err := q.RevokeUserTokens(ctx, id); err != nil {
			return fmt.Errorf("revoke tokens: %w", err)
		}
		if err := q.DeleteUserSessions(ctx, id); err != nil {
			return fmt.Errorf("delete sessions: %w", err)
		}
		if err := q.ExpireUserDeviceCodes(ctx, &id); err != nil {
			return fmt.Errorf("expire device codes: %w", err)
		}
		return nil
	})
}

func (i *Identity) administerAnother(ctx context.Context, p Principal, target UserID, change func(*Queries) error) (User, error) {
	if err := requireAccountAdmin(p, "manage accounts"); err != nil {
		return User{}, err
	}
	if target == p.User {
		return User{}, &apitypes.Error{Code: apitypes.Conflict, Message: "you cannot change your own role or status; ask another administrator"}
	}
	var user User
	err := pgx.BeginFunc(ctx, i.pool, func(tx pgx.Tx) error {
		q := i.queries.WithTx(tx)
		rows, err := q.LockUsers(ctx, []uuid.UUID{uuid.UUID(p.User), uuid.UUID(target)})
		if err != nil {
			return fmt.Errorf("lock users: %w", err)
		}
		callerStillAdministers, found := false, false
		for _, row := range rows {
			switch UserID(row.ID) {
			case p.User:
				callerStillAdministers = row.IsAdmin && UserStatus(row.Status) == UserActive
			case target:
				found = true
			}
		}
		if !callerStillAdministers {
			return ErrAdminRequired
		}
		if !found {
			return ErrNotFound
		}
		if err := change(q); err != nil {
			return err
		}
		if err := database.Notify(ctx, tx, ChannelAccess, target.String()); err != nil {
			return err
		}
		row, err := q.UserProfile(ctx, uuid.UUID(target))
		if err != nil {
			return fmt.Errorf("read user: %w", err)
		}
		user = userFrom(row)
		return nil
	})
	if err != nil {
		return User{}, fmt.Errorf("change account %s: %w", target, err)
	}
	return user, nil
}

func requireAccountAdmin(p Principal, action string) error {
	if !p.IsAdmin {
		return ErrAdminRequired
	}
	return p.RequireAccount(action)
}

func userFrom(row UserProfileRow) User {
	return User{
		ID: UserID(row.ID), Email: pick.Value(row.Email), DisplayName: row.DisplayName, AvatarURL: row.AvatarUrl,
		IsAdmin: row.IsAdmin, Status: UserStatus(row.Status), CreatedAt: row.CreatedAt,
	}
}
