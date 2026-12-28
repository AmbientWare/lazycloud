// Package identity owns users, sign-in, browser sessions, API tokens,
// workspaces, membership, invitations and the authorization policy every
// entry point applies.
package identity

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

var (
	// ErrUnauthenticated means the credential is missing, unknown, expired
	// or revoked.
	ErrUnauthenticated error = &apitypes.Error{Code: apitypes.Unauthenticated, Message: "a valid bearer token or session is required"}
	// ErrForbidden means the principal may not reach the workspace. A
	// non-administrator gets it for workspaces that do not exist too, so
	// names of other tenants' workspaces stay private.
	ErrForbidden error = &apitypes.Error{Code: apitypes.Forbidden, Message: "the token cannot reach this workspace"}
	// ErrNotFound means the named user, workspace or resource does not
	// exist.
	ErrNotFound error = &apitypes.Error{Code: apitypes.NotFound, Message: "not found"}
	// ErrExists means a user or workspace with that name already exists.
	ErrExists = errors.New("already exists")
	// ErrAdminRequired means the action needs a platform administrator.
	ErrAdminRequired error = &apitypes.Error{Code: apitypes.Forbidden, Message: "platform administrator access is required"}
)

// ChannelAccess wakes the requests being served to a user, or in a
// workspace, to check their access again; the payload is the user's or the
// workspace's id.
const ChannelAccess database.Channel = "lc_access"

type UserID uuid.UUID

func (id UserID) String() string { return uuid.UUID(id).String() }

type WorkspaceID uuid.UUID

func (id WorkspaceID) String() string { return uuid.UUID(id).String() }

type TokenID uuid.UUID

func (id TokenID) String() string { return uuid.UUID(id).String() }

type SessionID uuid.UUID

func (id SessionID) String() string { return uuid.UUID(id).String() }

// Principal is the authenticated caller of a public API request.
type Principal struct {
	User    UserID
	Email   string
	IsAdmin bool
	// TokenWorkspace is set when the token reaches only that workspace.
	TokenWorkspace *WorkspaceID
	// Token is the API token that authenticated the request; Session is
	// the browser session. At most one is set.
	Token   *TokenID
	Session *SessionID
}

// RequireAccount refuses a token restricted to one workspace: it carries
// no authority over the account, so it cannot act for it.
func (p Principal) RequireAccount() error {
	if p.TokenWorkspace != nil {
		return &apitypes.Error{Code: apitypes.Forbidden, Message: "a token restricted to one workspace cannot act for the account"}
	}
	return nil
}

// Role is a user's standing in one workspace.
type Role string

const (
	// RoleOwner owns the workspace; there is exactly one.
	RoleOwner Role = "owner"
	// RoleAdministrator invites, changes roles and removes members.
	RoleAdministrator Role = "administrator"
	// RoleMember deploys, runs and changes everything in the workspace.
	RoleMember Role = "member"
	// RoleViewer uses the apps it was given and changes nothing.
	RoleViewer Role = "viewer"
)

func (r Role) covers(required Role) bool { return r.rank() >= required.rank() }

func (r Role) rank() int {
	switch r {
	case RoleOwner:
		return 4
	case RoleAdministrator:
		return 3
	case RoleMember:
		return 2
	case RoleViewer:
		return 1
	}
	return 0
}

// WorkspaceState is a workspace's lifecycle state.
type WorkspaceState string

const (
	// WorkspaceActive accepts requests.
	WorkspaceActive WorkspaceState = "active"
	// WorkspaceDeleting refuses requests while the scheduler removes it.
	WorkspaceDeleting WorkspaceState = "deleting"
)

// Workspace is an authorized workspace.
type Workspace struct {
	ID    WorkspaceID
	Name  string
	State WorkspaceState
	// Role is the caller's role; empty for an administrator who is not a
	// member.
	Role      Role
	CreatedAt time.Time
	Apps      AppScope
	// Deletion is set on the workspaces identity returns to show.
	Deletion Deletion
}

// Deletion is whether a caller may delete a workspace or resume its
// deletion. The zero value refuses.
type Deletion struct {
	Allowed bool
	// Refusal is why not, for people.
	Refusal string
}

// AppScope is the apps a caller reaches in a workspace: every app, or for a
// viewer only the apps they were given.
type AppScope struct {
	Limited bool
	Names   []string
}

func (s AppScope) Reaches(app string) bool {
	return !s.Limited || slices.Contains(s.Names, app)
}

// Require answers ErrNotFound for an app outside the scope, as for an app
// that does not exist.
func (s AppScope) Require(apps ...string) error {
	for _, app := range apps {
		if !s.Reaches(app) {
			return apitypes.Missing(ErrNotFound, "app %s", app)
		}
	}
	return nil
}

func viewerScope(p Principal, role Role, apps []string) AppScope {
	if role != RoleViewer || p.IsAdmin {
		return AppScope{}
	}
	return AppScope{Limited: true, Names: apps}
}

// Config is what identity needs beyond the database.
type Config struct {
	// PublicURL is the dashboard origin, such as https://lazycloud.dev.
	// Invitation links and the sign-in callback are under it.
	PublicURL string
	WorkOS    WorkOSConfig
}

type Identity struct {
	pool    *pgxpool.Pool
	queries *Queries
	cfg     Config
	workos  *workOS

	usageMu sync.Mutex
	usage   map[TokenID]time.Time
}

// PublicURL is the dashboard origin.
func (i *Identity) PublicURL() string { return i.cfg.PublicURL }

func NewIdentity(pool *pgxpool.Pool, cfg Config) *Identity {
	return &Identity{
		pool: pool, queries: New(pool), cfg: cfg,
		workos: newWorkOS(cfg.WorkOS, cfg.PublicURL),
		usage:  map[TokenID]time.Time{},
	}
}

// TokenPrefix marks LazyCloud credentials so scanners, and the edge that
// keeps them from workloads, can recognize them.
const TokenPrefix = "lc_"

// DisplayPrefix is the part of a token kept to tell tokens apart: the marker
// and three characters of its 43, as the dashboard shows it.
func DisplayPrefix(token string) string {
	return token[:len(TokenPrefix)+3]
}

// NewToken returns a fresh credential and the digest to store. Tokens carry
// 32 random bytes, so a plain SHA-256 is a sufficient stored form.
func NewToken() (token string, digest []byte, err error) {
	return newSecret(TokenPrefix)
}

const secretBytes = 32

func newSecret(prefix string) (secret string, digest []byte, err error) {
	random, err := RandomSecret(secretBytes)
	if err != nil {
		return "", nil, err
	}
	secret = prefix + random
	return secret, HashToken(secret), nil
}

func RandomSecret(size int) (string, error) {
	raw := make([]byte, size)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generate secret: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// HashToken is the stored digest of token.
func HashToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// Authenticate resolves an API token to its principal and records its use.
func (i *Identity) Authenticate(ctx context.Context, token string) (Principal, error) {
	row, err := i.queries.AuthenticateToken(ctx, HashToken(token))
	if errors.Is(err, pgx.ErrNoRows) {
		return Principal{}, ErrUnauthenticated
	}
	if err != nil {
		return Principal{}, fmt.Errorf("authenticate token: %w", err)
	}
	id := TokenID(row.ID)
	i.recordTokenUse(id, time.Now())
	p := Principal{User: UserID(row.UserID), Email: pick.Value(row.Email), IsAdmin: row.IsAdmin, Token: &id}
	if row.WorkspaceID != nil {
		ws := WorkspaceID(*row.WorkspaceID)
		p.TokenWorkspace = &ws
	}
	return p, nil
}

func errWorkspaceDeleting(name string) error {
	return &apitypes.Error{Code: apitypes.Conflict, Message: fmt.Sprintf("workspace %s is being deleted", name)}
}

func lockWorkspaceActive(ctx context.Context, q *Queries, ws WorkspaceID) error {
	_, err := q.LockActiveWorkspace(ctx, uuid.UUID(ws))
	if errors.Is(err, pgx.ErrNoRows) {
		return &apitypes.Error{Code: apitypes.Conflict, Message: "the workspace is being deleted"}
	}
	if err != nil {
		return fmt.Errorf("lock workspace: %w", err)
	}
	return nil
}

// AuthorizeWorkspaceRole returns the named workspace when p may act in it
// with at least required: the token must reach it, the user must hold the
// role or be an administrator, and the workspace must not be deleting. An
// action open to RoleViewer stays within the workspace's Apps.
func (i *Identity) AuthorizeWorkspaceRole(ctx context.Context, p Principal, name string, required Role) (Workspace, error) {
	ws, err := i.reachWorkspace(ctx, p, name)
	if err != nil {
		return Workspace{}, err
	}
	return acting(p, ws, required)
}

// ReauthorizeWorkspace is AuthorizeWorkspaceRole for a workspace p was
// already authorized in, found by its id: the name it had then may since
// have become another workspace's.
func (i *Identity) ReauthorizeWorkspace(ctx context.Context, p Principal, id WorkspaceID, required Role) (Workspace, error) {
	row, err := i.queries.WorkspaceAccess(ctx, WorkspaceAccessParams{UserID: uuid.UUID(p.User), ID: new(uuid.UUID(id))})
	ws, err := reached(p, row, err)
	if err != nil {
		return Workspace{}, err
	}
	return acting(p, ws, required)
}

func acting(p Principal, ws Workspace, required Role) (Workspace, error) {
	if ws.State == WorkspaceDeleting {
		return Workspace{}, errWorkspaceDeleting(ws.Name)
	}
	if !p.IsAdmin && !ws.Role.covers(required) {
		return Workspace{}, &apitypes.Error{Code: apitypes.Forbidden, Message: fmt.Sprintf("this needs the %s role in the workspace", required)}
	}
	return ws, nil
}

func (i *Identity) reachWorkspace(ctx context.Context, p Principal, name string) (Workspace, error) {
	row, err := i.queries.WorkspaceAccess(ctx, WorkspaceAccessParams{UserID: uuid.UUID(p.User), Name: &name})
	return reached(p, row, err)
}

func reached(p Principal, row WorkspaceAccessRow, err error) (Workspace, error) {
	if errors.Is(err, pgx.ErrNoRows) {
		if p.IsAdmin && p.TokenWorkspace == nil {
			return Workspace{}, ErrNotFound
		}
		return Workspace{}, ErrForbidden
	}
	if err != nil {
		return Workspace{}, fmt.Errorf("read workspace access: %w", err)
	}
	if p.TokenWorkspace != nil && uuid.UUID(*p.TokenWorkspace) != row.ID {
		return Workspace{}, ErrForbidden
	}
	if row.Role == "" && !p.IsAdmin {
		return Workspace{}, ErrForbidden
	}
	return Workspace{
		ID: WorkspaceID(row.ID), Name: row.Name, State: WorkspaceState(row.State),
		Role: Role(row.Role), CreatedAt: row.CreatedAt,
		Apps: viewerScope(p, Role(row.Role), row.ViewerApps),
	}, nil
}

const maxMemberships = 1000

// Workspaces lists the workspaces p is a member of and its token reaches,
// deleting ones included.
func (i *Identity) Workspaces(ctx context.Context, p Principal) ([]Workspace, error) {
	rows, err := i.queries.MemberWorkspaces(ctx, MemberWorkspacesParams{
		UserID: uuid.UUID(p.User), RestrictTo: (*uuid.UUID)(p.TokenWorkspace), RowLimit: maxMemberships,
	})
	if err != nil {
		return nil, fmt.Errorf("list workspaces: %w", err)
	}
	out := make([]Workspace, len(rows))
	shown := make([]*Workspace, len(rows))
	for n, row := range rows {
		out[n] = Workspace{ID: WorkspaceID(row.ID), Name: row.Name, State: WorkspaceState(row.State), Role: Role(row.Role), CreatedAt: row.CreatedAt}
		shown[n] = &out[n]
	}
	if err := decideDeletion(ctx, i.queries, p, shown...); err != nil {
		return nil, err
	}
	return out, nil
}

// CreateUser adds a user. Administrators reach every workspace.
func (i *Identity) CreateUser(ctx context.Context, email string, admin bool) (UserID, error) {
	id, err := i.queries.InsertUser(ctx, InsertUserParams{Email: &email, IsAdmin: admin})
	if database.IsUniqueViolation(err) {
		return UserID{}, fmt.Errorf("user %s: %w", email, ErrExists)
	}
	if err != nil {
		return UserID{}, fmt.Errorf("insert user: %w", err)
	}
	return UserID(id), nil
}

// CreateWorkspace adds a workspace owned by the user with ownerEmail. It is
// the bootstrap path of the admin command.
func (i *Identity) CreateWorkspace(ctx context.Context, name, ownerEmail string) (Workspace, error) {
	var ws Workspace
	err := pgx.BeginFunc(ctx, i.pool, func(tx pgx.Tx) error {
		owner, err := userIDByEmail(ctx, i.queries.WithTx(tx), ownerEmail)
		if err != nil {
			return err
		}
		ws, err = addWorkspace(ctx, tx, name, owner)
		return err
	})
	if err != nil {
		return Workspace{}, fmt.Errorf("create workspace: %w", err)
	}
	return ws, nil
}

func addWorkspace(ctx context.Context, tx pgx.Tx, name string, owner UserID) (Workspace, error) {
	if err := billing.AdmitWorkspace(ctx, tx, uuid.UUID(owner)); err != nil {
		return Workspace{}, err
	}
	q := New(tx)
	row, err := q.InsertWorkspace(ctx, name)
	if database.IsUniqueViolation(err) {
		return Workspace{}, fmt.Errorf("workspace %s: %w", name, ErrExists)
	}
	if err != nil {
		return Workspace{}, fmt.Errorf("insert workspace: %w", err)
	}
	if err := q.InsertMember(ctx, InsertMemberParams{WorkspaceID: row.ID, UserID: uuid.UUID(owner), Role: string(RoleOwner)}); err != nil {
		return Workspace{}, fmt.Errorf("insert owner membership: %w", err)
	}
	return Workspace{ID: WorkspaceID(row.ID), Name: name, State: WorkspaceActive, Role: RoleOwner, CreatedAt: row.CreatedAt}, nil
}

// CreateToken issues an API token for the user with email, restricted to
// workspace when it is not empty. The token is returned once and only its
// digest is stored. It is the bootstrap path of the admin command.
func (i *Identity) CreateToken(ctx context.Context, email, workspace, name string) (string, error) {
	user, err := userIDByEmail(ctx, i.queries, email)
	if err != nil {
		return "", err
	}
	var restrict *uuid.UUID
	if workspace != "" {
		ws, err := i.queries.WorkspaceByName(ctx, workspace)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", fmt.Errorf("workspace %s: %w", workspace, ErrNotFound)
		}
		if err != nil {
			return "", fmt.Errorf("read workspace: %w", err)
		}
		restrict = &ws.ID
	}
	token, digest, err := NewToken()
	if err != nil {
		return "", err
	}
	if _, err := i.queries.InsertToken(ctx, InsertTokenParams{
		UserID: uuid.UUID(user), WorkspaceID: restrict, Name: name, TokenHash: digest, Prefix: DisplayPrefix(token),
	}); err != nil {
		return "", fmt.Errorf("insert token: %w", err)
	}
	return token, nil
}

// CreateSession opens a browser session for the user with email, as a
// sign-in would, and returns its cookie value. It is the admin command's way
// into the dashboard where sign-in is not configured, such as a local stack.
func (i *Identity) CreateSession(ctx context.Context, email string) (Session, error) {
	user, err := userIDByEmail(ctx, i.queries, email)
	if err != nil {
		return Session{}, err
	}
	return openSession(ctx, i.queries, user, nil)
}

// UserIDByEmail is the user with email, or ErrNotFound.
func (i *Identity) UserIDByEmail(ctx context.Context, email string) (UserID, error) {
	return userIDByEmail(ctx, i.queries, email)
}

func userIDByEmail(ctx context.Context, q *Queries, email string) (UserID, error) {
	user, err := q.UserByEmail(ctx, email)
	if errors.Is(err, pgx.ErrNoRows) {
		return UserID{}, fmt.Errorf("user %s: %w", email, ErrNotFound)
	}
	if err != nil {
		return UserID{}, fmt.Errorf("read user: %w", err)
	}
	return UserID(user.ID), nil
}

// Housekeeping removes expired sessions, app sessions and device codes, and
// feedback deleted more than a day ago. It is bounded per call; the
// scheduler runs it periodically.
func (i *Identity) Housekeeping(ctx context.Context, logger *slog.Logger) error {
	const limit = 1000
	sessions, err := i.queries.PruneSessions(ctx, limit)
	if err != nil {
		return fmt.Errorf("prune sessions: %w", err)
	}
	appSessions, err := i.queries.PruneAppSessions(ctx, limit)
	if err != nil {
		return fmt.Errorf("prune app sessions: %w", err)
	}
	codes, err := i.queries.PruneDeviceCodes(ctx, limit)
	if err != nil {
		return fmt.Errorf("prune device codes: %w", err)
	}
	feedback, err := i.queries.PruneFeedback(ctx, limit)
	if err != nil {
		return fmt.Errorf("prune feedback: %w", err)
	}
	if sessions > 0 || appSessions > 0 || codes > 0 || feedback > 0 {
		logger.InfoContext(ctx, "identity housekeeping", "sessions", sessions, "app_sessions", appSessions, "device_codes", codes, "feedback", feedback)
	}
	return nil
}
