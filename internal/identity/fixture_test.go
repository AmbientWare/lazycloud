package identity

import (
	"io"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/identity/identitytest"
)

const publicURL = "https://dashboard.test"

type signInAccount = identitytest.Account

type fixture struct {
	t    *testing.T
	pool *pgxpool.Pool
	id   *Identity
	wos  *identitytest.WorkOS
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	pool := dbtest.New(t)
	wos := identitytest.NewWorkOS(t, publicURL)
	return &fixture{t: t, pool: pool, wos: wos, id: NewIdentity(pool, Config{PublicURL: publicURL, WorkOS: WorkOSConfig{
		ClientID: identitytest.ClientID, APIKey: identitytest.APIKey, APIURL: wos.URL,
	}, ConnectorKey: []byte("connector test key")})}
}

func (f *fixture) signIn(account signInAccount) Principal {
	f.t.Helper()
	token := f.sessionToken(account, "code-"+account.ID)
	p, err := f.id.AuthenticateSession(f.t.Context(), token)
	if err != nil {
		f.t.Fatal(err)
	}
	f.unlimited(p.User)
	return p
}

func (f *fixture) unlimited(user UserID) {
	f.t.Helper()
	b := billing.NewBilling(f.pool, billing.Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := b.SetComplimentary(f.t.Context(), uuid.UUID(user), true); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) sessionToken(account signInAccount, code string) string {
	f.t.Helper()
	start, err := f.id.BeginSignIn("")
	if err != nil {
		f.t.Fatal(err)
	}
	state := f.wos.Authorize(start.AuthorizeURL, code, account)
	session, err := f.id.CompleteSignIn(f.t.Context(), start.Cookie, state, code)
	if err != nil {
		f.t.Fatalf("sign in %s: %v", account.Email, err)
	}
	return session.Token
}

func (f *fixture) account(email string, admin bool) Principal {
	f.t.Helper()
	user, err := f.id.CreateUser(f.t.Context(), email, admin)
	if err != nil {
		f.t.Fatal(err)
	}
	f.unlimited(user)
	return f.tokenPrincipal(email, "")
}

func (f *fixture) tokenPrincipal(email, workspace string) Principal {
	f.t.Helper()
	token, err := f.id.CreateToken(f.t.Context(), email, workspace, "test")
	if err != nil {
		f.t.Fatal(err)
	}
	p, err := f.id.Authenticate(f.t.Context(), token)
	if err != nil {
		f.t.Fatal(err)
	}
	return p
}
