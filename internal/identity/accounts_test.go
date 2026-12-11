package identity

import (
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AmbientWare/lazycloud/internal/identity/identitytest"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

func TestSignIn(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	octo := signInAccount{ID: "user_101", FirstName: "Octo", LastName: "Cat", Email: "Octo_Cat@example.com", Verified: true}
	dbtest.Exec(t, f.pool, "insert into admin_alerts (email) values ('ops@example.com')")
	alerts := func() int {
		t.Helper()
		return dbtest.One[int](t, f.pool, "select count(*)::int from email_outbox where recipient = 'ops@example.com'")
	}

	p := f.signIn(octo)
	if n := alerts(); n != 1 {
		t.Fatalf("a first sign-in queued %d administrator alerts, want 1", n)
	}
	me, err := f.id.Me(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if me.DisplayName != "Octo Cat" || me.Email != "Octo_Cat@example.com" || me.IsAdmin {
		t.Fatalf("profile %+v", me)
	}
	workspaces, err := f.id.Workspaces(ctx, p)
	if err != nil || len(workspaces) != 1 || workspaces[0].Name != "octo-cat" || workspaces[0].Role != RoleOwner {
		t.Fatalf("workspaces %+v %v", workspaces, err)
	}

	again := f.signIn(octo)
	if again.User != p.User {
		t.Fatalf("second sign-in made user %s, want %s", again.User, p.User)
	}
	if n := alerts(); n != 1 {
		t.Fatalf("a repeat sign-in left %d administrator alerts, want 1", n)
	}
	other := f.signIn(signInAccount{ID: "user_102", Email: "octo-cat@second.example", Verified: true})
	ws, _ := f.id.Workspaces(ctx, other)
	if len(ws) != 1 || ws[0].Name != "octo-cat-2" {
		t.Fatalf("collision workspace %+v", ws)
	}
	again2, _ := f.id.Workspaces(ctx, again)
	if len(again2) != 1 {
		t.Fatalf("repeat sign-in workspaces %+v", again2)
	}

	if _, err := f.id.CreateUser(ctx, "Admin@Example.com", true); err != nil {
		t.Fatal(err)
	}
	alerted := alerts()
	admin := f.signIn(signInAccount{ID: "user_103", Email: "admin@example.com", Verified: true})
	if !admin.IsAdmin {
		t.Fatalf("linked admin %+v", admin)
	}
	if n := alerts(); n != alerted {
		t.Fatalf("linking a pre-made account queued %d administrator alerts, want none", n-alerted)
	}
	unverified := f.signIn(signInAccount{ID: "user_104", Email: "admin@example.com", Verified: false})
	if unverified.IsAdmin || unverified.Email != "" {
		t.Fatalf("unverified email linked: %+v", unverified)
	}

	dbtest.Exec(t, f.pool, "update users set status = 'disabled' where workos_user_id = 'user_101'")
	start, err := f.id.BeginSignIn("/activate?code=BCDF-GHJK")
	if err != nil {
		t.Fatal(err)
	}
	state := f.wos.Authorize(start.AuthorizeURL, "disabled-code", octo)
	if _, err := f.id.CompleteSignIn(ctx, start.Cookie, state, "disabled-code"); !errors.Is(err, ErrAccountDisabled) {
		t.Fatalf("disabled account: %v", err)
	}
	sessionToken := f.sessionToken(signInAccount{ID: "user_105", Email: "temp@example.com", Verified: true}, "temp")
	dbtest.Exec(t, f.pool, "update users set status = 'disabled' where workos_user_id = 'user_105'")
	if _, err := f.id.AuthenticateSession(ctx, sessionToken); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("disabled session: %v", err)
	}
}

func TestSignInGivesAnAccountAWorkspaceWhileItsOnlyOneIsBeingDeleted(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	account := signInAccount{ID: "user_201", Email: "solo@example.com", Verified: true}
	// The account stays on the free plan, which allows one workspace.
	signIn := func() Principal {
		t.Helper()
		p, err := f.id.AuthenticateSession(t.Context(), f.sessionToken(account, "code-"+account.ID))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	signIn()
	dbtest.Exec(t, f.pool, "update workspaces set state = 'deleting', deletion_requested_at = now()")

	workspaces, err := f.id.Workspaces(t.Context(), signIn())
	if err != nil {
		t.Fatal(err)
	}
	var active []Workspace
	for _, ws := range workspaces {
		if ws.State == WorkspaceActive {
			active = append(active, ws)
		}
	}
	if len(workspaces) != 2 || len(active) != 1 || active[0].Role != RoleOwner {
		t.Fatalf("workspaces after signing in again %+v, want the one being deleted and a new one the account owns", workspaces)
	}
	if again, err := f.id.Workspaces(t.Context(), signIn()); err != nil || len(again) != 2 {
		t.Fatalf("workspaces after a third sign-in %+v %v, want no more", again, err)
	}
}

func TestSignInRefusals(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	account := signInAccount{ID: "user_7", Email: "seven@example.com", Verified: true}

	for _, path := range []string{"//evil.test", "https://evil.test", "/a/../b", "/\\evil", "relative"} {
		if _, err := f.id.BeginSignIn(path); !errors.Is(err, ErrReturnPath) {
			t.Errorf("return path %q: %v", path, err)
		}
	}
	start, err := f.id.BeginSignIn("/w/acme")
	if err != nil {
		t.Fatal(err)
	}
	state := f.wos.Authorize(start.AuthorizeURL, "c1", account)
	if _, err := f.id.CompleteSignIn(ctx, start.Cookie, state+"x", "c1"); !errors.Is(err, ErrSignInState) {
		t.Fatalf("forged state: %v", err)
	}
	other, _ := f.id.BeginSignIn("")
	if _, err := f.id.CompleteSignIn(ctx, other.Cookie, state, "c1"); !errors.Is(err, ErrSignInState) {
		t.Fatalf("another browser's cookie: %v", err)
	}
	refused := account
	refused.Refuse = true
	start2, _ := f.id.BeginSignIn("")
	state2 := f.wos.Authorize(start2.AuthorizeURL, "c2", refused)
	var provider *WorkOSError
	if _, err := f.id.CompleteSignIn(ctx, start2.Cookie, state2, "c2"); !errors.As(err, &provider) || !provider.Refused {
		t.Fatalf("refused code: %v", err)
	}
	session, err := f.id.CompleteSignIn(ctx, start.Cookie, state, "c1")
	if err != nil || session.ReturnTo != "/w/acme" {
		t.Fatalf("session %+v %v", session, err)
	}
	unconfigured := NewIdentity(f.pool, Config{PublicURL: publicURL})
	if _, err := unconfigured.BeginSignIn(""); !errors.Is(err, ErrSignInUnavailable) {
		t.Fatalf("unconfigured: %v", err)
	}
}

func TestConcurrentFirstSignIn(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	account := signInAccount{ID: "user_55", Email: "racer@example.com", Verified: true}
	const n = 6
	users := make([]UserID, n)
	var wg sync.WaitGroup
	for i := range n {
		start, err := f.id.BeginSignIn("")
		if err != nil {
			t.Fatal(err)
		}
		code := "race-" + string(rune('a'+i))
		state := f.wos.Authorize(start.AuthorizeURL, code, account)
		wg.Go(func() {
			session, err := f.id.CompleteSignIn(t.Context(), start.Cookie, state, code)
			if err != nil {
				t.Error(err)
				return
			}
			p, err := f.id.AuthenticateSession(t.Context(), session.Token)
			if err != nil {
				t.Error(err)
				return
			}
			users[i] = p.User
		})
	}
	wg.Wait()
	for _, u := range users[1:] {
		if u != users[0] {
			t.Fatalf("users %v", users)
		}
	}
	var accounts, workspaces int
	if err := f.pool.QueryRow(t.Context(), "select (select count(*) from users), (select count(*) from workspaces)").Scan(&accounts, &workspaces); err != nil {
		t.Fatal(err)
	}
	if accounts != 1 || workspaces != 1 {
		t.Fatalf("%d users, %d workspaces", accounts, workspaces)
	}
}

func TestSignOutEndsOnlyThatSession(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	account := signInAccount{ID: "user_9", Email: "nine@example.com", Verified: true}
	first := f.sessionToken(account, "browser-1")
	second := f.sessionToken(account, "browser-2")
	p, err := f.id.AuthenticateSession(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	leave, err := f.id.SignOut(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if leave == nil || f.wos.CheckedSignOutSession(*leave) != identitytest.SessionBegunBy("browser-1") {
		t.Fatalf("sign-out leaves the WorkOS session of that sign-in open: %v", leave)
	}
	if _, err := f.id.AuthenticateSession(ctx, first); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("signed-out session: %v", err)
	}
	if _, err := f.id.AuthenticateSession(ctx, second); err != nil {
		t.Fatalf("other session: %v", err)
	}
	dbtest.Exec(t, f.pool, "update sessions set created_at = now() - make_interval(secs => $1), expires_at = now() + interval '30 minutes'",
		(SessionMaxAge - time.Hour).Seconds())
	if _, err := f.id.AuthenticateSession(ctx, second); err != nil {
		t.Fatalf("session near its maximum age: %v", err)
	}
	token := f.tokenPrincipal("nine@example.com", "")
	if _, err := f.id.SignOut(ctx, token); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("token sign-out: %v", err)
	}
	dbtest.Exec(t, f.pool, "update sessions set created_at = created_at - interval '2 hours', expires_at = expires_at - interval '2 hours'")
	if _, err := f.id.AuthenticateSession(ctx, second); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("a session used near its maximum age outlives that age: %v", err)
	}
	if err := f.id.Housekeeping(ctx, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := f.pool.QueryRow(ctx, "select count(*) from sessions").Scan(&left); err != nil || left != 0 {
		t.Fatalf("sessions left %d %v", left, err)
	}
}

func TestDeviceLogin(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	person := f.signIn(signInAccount{ID: "user_1", Email: "dev@example.com", Verified: true})

	start, err := f.id.StartDeviceLogin(ctx, "  cli@laptop ")
	if err != nil {
		t.Fatal(err)
	}
	poll := func() DevicePoll {
		t.Helper()
		p, err := f.id.PollDeviceLogin(ctx, start.DeviceCode)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if p := poll(); p.Status != DevicePending || p.Token != "" {
		t.Fatalf("first poll %+v", p)
	}
	if p := poll(); p.Status != DeviceSlowDown {
		t.Fatalf("early poll %+v", p)
	}
	code, err := f.id.DeviceLogin(ctx, person, "  "+strings.ToLower(start.UserCode[:4])+start.UserCode[5:])
	if err != nil || code.ClientName != "cli@laptop" || code.Status != DevicePending {
		t.Fatalf("lookup %+v %v", code, err)
	}
	ws, _ := f.id.Workspaces(ctx, person)
	restricted := f.tokenPrincipal("dev@example.com", ws[0].Name)
	if _, err := f.id.ApproveDeviceLogin(ctx, restricted, start.UserCode); apitypes.CodeOf(err) != apitypes.Forbidden {
		t.Fatalf("restricted approve: %v", err)
	}
	if _, err := f.id.DenyDeviceLogin(ctx, restricted, start.UserCode); apitypes.CodeOf(err) != apitypes.Forbidden {
		t.Fatalf("restricted deny: %v", err)
	}
	if _, err := f.id.DeviceLogin(ctx, restricted, start.UserCode); apitypes.CodeOf(err) != apitypes.Forbidden {
		t.Fatalf("restricted read: %v", err)
	}
	if _, err := f.id.ApproveDeviceLogin(ctx, person, start.UserCode); err != nil {
		t.Fatal(err)
	}
	if _, err := f.id.DenyDeviceLogin(ctx, person, start.UserCode); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("deny after approve: %v", err)
	}
	dbtest.Exec(t, f.pool, "update device_codes set last_polled_at = now() - interval '1 minute'")
	approved := poll()
	if approved.Status != DeviceApproved || approved.Token == "" {
		t.Fatalf("approved poll %+v", approved)
	}
	device, err := f.id.Authenticate(ctx, approved.Token)
	if err != nil || device.User != person.User || device.TokenWorkspace != nil {
		t.Fatalf("device token %+v %v", device, err)
	}
	page, err := f.id.ListTokens(ctx, person, false, nil, 10)
	if err != nil || len(page.Tokens) != 1 || page.Tokens[0].Device || page.Tokens[0].Workspace == nil {
		t.Fatalf("tokens without device %+v %v", page, err)
	}
	page, _ = f.id.ListTokens(ctx, person, true, nil, 10)
	if len(page.Tokens) != 2 || !page.Tokens[0].Device || page.Tokens[0].Name != "cli@laptop" {
		t.Fatalf("device tokens %+v", page)
	}
	if _, err := f.id.PollDeviceLogin(ctx, start.DeviceCode); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("second claim: %v", err)
	}

	denied, _ := f.id.StartDeviceLogin(ctx, "")
	if _, err := f.id.DenyDeviceLogin(ctx, person, denied.UserCode); err != nil {
		t.Fatal(err)
	}
	if p, err := f.id.PollDeviceLogin(ctx, denied.DeviceCode); err != nil || p.Status != DeviceDenied {
		t.Fatalf("denied poll %+v %v", p, err)
	}

	expired, _ := f.id.StartDeviceLogin(ctx, "")
	dbtest.Exec(t, f.pool, "update device_codes set expires_at = now() - interval '1 second' where user_code = $1", expired.UserCode)
	if p, err := f.id.PollDeviceLogin(ctx, expired.DeviceCode); err != nil || p.Status != DeviceExpired {
		t.Fatalf("expired poll %+v %v", p, err)
	}
	if _, err := f.id.ApproveDeviceLogin(ctx, person, expired.UserCode); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("approve expired: %v", err)
	}
	if _, err := f.id.PollDeviceLogin(ctx, "dc_unknown"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown device code: %v", err)
	}
	if _, err := f.id.DeviceLogin(ctx, person, "BCD"); apitypes.CodeOf(err) != apitypes.InvalidRequest {
		t.Fatalf("short code: %v", err)
	}
}

func TestAccountTokens(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	owner := f.account("owner@example.com", false)

	week := 7 * 24 * time.Hour
	secrets := map[string]string{}
	ids := map[string]TokenID{}
	for _, name := range []string{"a", "b", "c"} {
		var lifetime *time.Duration
		if name == "b" {
			lifetime = &week
		}
		secret, token, err := f.id.CreateAccountToken(ctx, owner, name, lifetime)
		if err != nil {
			t.Fatal(err)
		}
		secrets[name], ids[name] = secret, token.ID
		if token.Prefix != DisplayPrefix(secret) {
			t.Fatalf("issued prefix %q of %q", token.Prefix, secret)
		}
	}
	first, err := f.id.ListTokens(ctx, owner, true, nil, 2)
	if err != nil || len(first.Tokens) != 2 || first.Tokens[0].Name != "c" || first.Next == nil {
		t.Fatalf("first page %+v %v", first, err)
	}
	second, _ := f.id.ListTokens(ctx, owner, true, first.Next, 2)
	if len(second.Tokens) != 2 || second.Tokens[0].Name != "a" || second.Tokens[1].Name != "test" || second.Next != nil {
		t.Fatalf("second page %+v", second)
	}
	if first.Tokens[0].Prefix != DisplayPrefix(secrets["c"]) {
		t.Fatalf("listed prefix %q", first.Tokens[0].Prefix)
	}
	if first.Tokens[1].ExpiresAt == nil {
		t.Fatalf("expiry %+v", first.Tokens[1])
	}

	if err := f.id.RevokeToken(ctx, owner, *owner.Token); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("self revoke: %v", err)
	}
	outsider := f.account("outsider@example.com", false)
	if err := f.id.RevokeToken(ctx, outsider, ids["c"]); !errors.Is(err, ErrNotFound) {
		t.Fatalf("outsider revoke: %v", err)
	}
	if err := f.id.RevokeToken(ctx, owner, ids["c"]); err != nil {
		t.Fatal(err)
	}
	if _, err := f.id.Authenticate(ctx, secrets["c"]); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("revoked token: %v", err)
	}

	dbtest.Exec(t, f.pool, "update api_tokens set expires_at = now() - interval '1 second' where name = 'b'")
	if _, err := f.id.Authenticate(ctx, secrets["b"]); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("expired token: %v", err)
	}
	if _, err := f.id.Authenticate(ctx, secrets["a"]); err != nil {
		t.Fatal(err)
	}
	page, _ := f.id.ListTokens(ctx, owner, true, nil, 10)
	if len(page.Tokens) != 3 {
		t.Fatalf("after revoke %+v", page)
	}

	if page.Tokens[len(page.Tokens)-1].LastUsedAt != nil {
		t.Fatalf("last used before flush: %+v", page.Tokens)
	}
	if err := f.id.FlushTokenUse(ctx); err != nil {
		t.Fatal(err)
	}
	page, _ = f.id.ListTokens(ctx, owner, true, nil, 10)
	used := 0
	for _, token := range page.Tokens {
		if token.LastUsedAt != nil {
			used++
		}
	}
	if used != 2 {
		t.Fatalf("last used after flush: %+v", page.Tokens)
	}

	ws, err := f.id.CreateWorkspace(ctx, "solo", "owner@example.com")
	if err != nil {
		t.Fatal(err)
	}
	restricted := f.tokenPrincipal("owner@example.com", ws.Name)
	if _, _, err := f.id.CreateAccountToken(ctx, restricted, "x", nil); apitypes.CodeOf(err) != apitypes.Forbidden {
		t.Fatalf("restricted create: %v", err)
	}
}
