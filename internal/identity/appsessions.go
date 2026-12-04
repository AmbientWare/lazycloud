package identity

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/pick"
)

const (
	appSessionTTL    = 7 * 24 * time.Hour
	appCodeTTL       = time.Minute
	appSessionPrefix = "lca_"
)

// BeginAppSession issues the one-time code that signs the person of the
// dashboard session in to the workload at host. The caller has authorized
// them for that workload. Signing out of the dashboard ends the app session.
func (i *Identity) BeginAppSession(ctx context.Context, session SessionID, host string) (string, error) {
	code, digest, err := newSecret(appSessionPrefix)
	if err != nil {
		return "", err
	}
	if err := i.queries.InsertAppSession(ctx, InsertAppSessionParams{
		SessionID: uuid.UUID(session), Host: host, CodeHash: digest, ExpiresAt: time.Now().Add(appCodeTTL),
	}); err != nil {
		return "", fmt.Errorf("insert app session: %w", err)
	}
	return code, nil
}

// AppSession is a new sign-in to one workload host. Token goes into that
// host's cookie and is never readable again.
type AppSession struct {
	Token     string
	ExpiresAt time.Time
}

// RedeemAppSession trades a code from BeginAppSession for the session, once
// and only on the host the code was issued for.
func (i *Identity) RedeemAppSession(ctx context.Context, code, host string) (AppSession, error) {
	token, digest, err := newSecret(appSessionPrefix)
	if err != nil {
		return AppSession{}, err
	}
	expires := time.Now().Add(appSessionTTL)
	redeemed, err := i.queries.RedeemAppSession(ctx, RedeemAppSessionParams{
		TokenHash: digest, ExpiresAt: expires, CodeHash: HashToken(code), Host: host,
	})
	if err != nil {
		return AppSession{}, fmt.Errorf("redeem app session: %w", err)
	}
	if redeemed == 0 {
		return AppSession{}, ErrUnauthenticated
	}
	return AppSession{Token: token, ExpiresAt: expires}, nil
}

// AuthenticateAppSession resolves the cookie of a workload host to its
// principal. A session opened on another host does not authenticate.
func (i *Identity) AuthenticateAppSession(ctx context.Context, token, host string) (Principal, error) {
	row, err := i.queries.AuthenticateAppSession(ctx, AuthenticateAppSessionParams{TokenHash: HashToken(token), Host: host})
	if errors.Is(err, pgx.ErrNoRows) {
		return Principal{}, ErrUnauthenticated
	}
	if err != nil {
		return Principal{}, fmt.Errorf("authenticate app session: %w", err)
	}
	return Principal{User: UserID(row.UserID), Email: pick.Value(row.Email), IsAdmin: row.IsAdmin}, nil
}
