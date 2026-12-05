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
	// TokenWorkspaces is set when the token reaches only those workspaces;
	// an empty list reaches none.
	TokenWorkspaces []WorkspaceID
	// Token is the API token that authenticated the request; Session is
	// the browser session. At most one is set.
	Token   *TokenID
	Session *SessionID
}

// RequireAccount refuses a token restricted to chosen workspaces: it carries
// no authority over the account, so it cannot act for it.
func (p Principal) RequireAccount(action string) error {
	if p.TokenWorkspaces != nil {
		return &apitypes.Error{Code: apitypes.Forbidden, Message: "a token restricted to chosen workspaces cannot " + action}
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
	// RoleMember uses the workspace.
	RoleMember Role = "member"
)

func (r Role) covers(required Role) bool { return r.rank() >= required.rank() }

func (r Role) rank() int {
	switch r {
	case RoleOwner:
		return 3
	case RoleAdministrator:
		return 2
	case RoleMember:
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
}

// Config is what identity needs beyond the database.
type Config struct {
	// PublicURL is the dashboard origin, such as https://lazycloud.dev.
	// Invitation links and the sign-in callback are under it.
	PublicURL string
	WorkOS    WorkOSConfig
	// ConnectorKey signs the client ids connector hosts register with.
	ConnectorKey []byte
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
	switch {
	case row.ConnectorID != nil:
		p.TokenWorkspaces = make([]WorkspaceID, len(row.ConnectorWorkspaces))
		for n, ws := range row.ConnectorWorkspaces {
			p.TokenWorkspaces[n] = WorkspaceID(ws)
		}
	case row.WorkspaceID != nil:
		p.TokenWorkspaces = []WorkspaceID{WorkspaceID(*row.WorkspaceID)}
	}
	return p, nil
}

// AuthorizeWorkspace returns the named workspace when p may act in it: the
// token must reach it, the user must be a member or an administrator, and
// the workspace must not be deleting.
func (i *Identity) AuthorizeWorkspace(ctx context.Context, p Principal, name string) (Workspace, error) {
	ws, err := i.reachWorkspace(ctx, p, name)
	if err != nil {
		return Workspace{}, err
	}
	if ws.State == WorkspaceDeleting {
		return Workspace{}, errWorkspaceDeleting(ws.Name)
	}
	return ws, nil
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

// AuthorizeWorkspaceRole is AuthorizeWorkspace for actions that need at
// least required. Administrators pass without membership.
func (i *Identity) AuthorizeWorkspaceRole(ctx context.Context, p Principal, name string, required Role) (Workspace, error) {
	ws, err := i.AuthorizeWorkspace(ctx, p, name)
	if err != nil {
		return Workspace{}, err
	}
	if !p.IsAdmin && !ws.Role.covers(required) {
		return Workspace{}, &apitypes.Error{Code: apitypes.Forbidden, Message: fmt.Sprintf("this needs the %s role in the workspace", required)}
	}
	return ws, nil
}

func (i *Identity) reachWorkspace(ctx context.Context, p Principal, name string) (Workspace, error) {
	row, err := i.queries.WorkspaceAccess(ctx, WorkspaceAccessParams{UserID: uuid.UUID(p.User), Name: name})
	if errors.Is(err, pgx.ErrNoRows) {
		if p.IsAdmin && p.TokenWorkspaces == nil {
			return Workspace{}, ErrNotFound
		}
		return Workspace{}, ErrForbidden
	}
	if err != nil {
		return Workspace{}, fmt.Errorf("read workspace access: %w", err)
	}
	if p.TokenWorkspaces != nil && !slices.Contains(p.TokenWorkspaces, WorkspaceID(row.ID)) {
		return Workspace{}, ErrForbidden
	}
	if row.Role == "" && !p.IsAdmin {
		return Workspace{}, ErrForbidden
	}
	return Workspace{
		ID: WorkspaceID(row.ID), Name: row.Name, State: WorkspaceState(row.State),
		Role: Role(row.Role), CreatedAt: row.CreatedAt,
	}, nil
}

const maxMemberships = 1000

// Workspaces lists the workspaces p is a member of and its token reaches,
// deleting ones included.
func (i *Identity) Workspaces(ctx context.Context, p Principal) ([]Workspace, error) {
	var restrict []uuid.UUID
	if p.TokenWorkspaces != nil {
		restrict = make([]uuid.UUID, len(p.TokenWorkspaces))
		for n, ws := range p.TokenWorkspaces {
			restrict[n] = uuid.UUID(ws)
		}
	}
	rows, err := i.queries.MemberWorkspaces(ctx, MemberWorkspacesParams{
		UserID: uuid.UUID(p.User), RestrictTo: restrict, RowLimit: maxMemberships,
	})
	if err != nil {
		return nil, fmt.Errorf("list workspaces: %w", err)
	}
	out := make([]Workspace, len(rows))
	for n, row := range rows {
		out[n] = Workspace{ID: WorkspaceID(row.ID), Name: row.Name, State: WorkspaceState(row.State), Role: Role(row.Role), CreatedAt: row.CreatedAt}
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

// Housekeeping removes expired sessions, app sessions, device codes and
// connector codes, connectors idle past ConnectorIdleLimit, and feedback
// deleted more than a day ago. It is bounded per call; the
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
	connectorCodes, err := i.queries.PruneConnectorCodes(ctx, limit)
	if err != nil {
		return fmt.Errorf("prune connector codes: %w", err)
	}
	connectors, err := i.queries.PruneConnectors(ctx, PruneConnectorsParams{IdleSeconds: ConnectorIdleLimit.Seconds(), RowLimit: limit})
	if err != nil {
		return fmt.Errorf("prune connectors: %w", err)
	}
	retired, err := i.queries.PruneRetiredConnectorTokens(ctx, PruneRetiredConnectorTokensParams{AgeSeconds: ConnectorIdleLimit.Seconds(), RowLimit: limit})
	if err != nil {
		return fmt.Errorf("prune retired connector tokens: %w", err)
	}
	if sessions+appSessions+codes+feedback+connectorCodes+connectors+retired > 0 {
		logger.InfoContext(ctx, "identity housekeeping", "sessions", sessions, "app_sessions", appSessions, "device_codes", codes,
			"feedback", feedback, "connector_codes", connectorCodes, "connectors", connectors, "retired_connector_tokens", retired)
	}
	return nil
}
