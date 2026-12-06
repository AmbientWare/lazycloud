package edge

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

func TestABrowserReachesAnAuthorizedAppOnlyThroughAMembersSignIn(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := newTestEdge(t, pool)
	ctx := t.Context()
	const subdomain = "gated-0123abcd"
	const host = subdomain + ".lazycloud.localhost:8082"
	machine := dbtest.NewHost(t, pool, 4000, 1<<32)
	routedWorkload(t, pool, machine, subdomain, 1, 1)
	if _, err := pool.Exec(ctx, `update releases set spec = '{"authorized": true}'`); err != nil {
		t.Fatal(err)
	}
	dbtest.OwnWorkspaces(t, pool)
	principal := func(email string, role identity.Role) identity.Principal {
		id, err := e.identity.CreateUser(ctx, email, false)
		if err != nil {
			t.Fatal(err)
		}
		if role != "" {
			if _, err := pool.Exec(ctx, `
insert into workspace_members (workspace_id, user_id, role) select id, $1, $3 from workspaces where name = $2`, id, subdomain, string(role)); err != nil {
				t.Fatal(err)
			}
		}
		session, err := e.identity.CreateSession(ctx, email)
		if err != nil {
			t.Fatal(err)
		}
		p, err := e.identity.AuthenticateSession(ctx, session.Token)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	member, outsider := principal("member@example.test", identity.RoleMember), principal("outsider@example.test", "")
	viewer := principal("viewer@example.test", identity.RoleViewer)

	send := func(method, target string, header map[string]string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, method, "http://"+host+target, nil)
		for name, value := range header {
			r.Header.Set(name, value)
		}
		for _, c := range cookies {
			r.AddCookie(c)
		}
		w := httptest.NewRecorder()
		e.ServeHTTP(w, r)
		return w
	}
	cookie := func(resp *httptest.ResponseRecorder, prefix string) *http.Cookie {
		for _, line := range resp.Header().Values("Set-Cookie") {
			if c, err := http.ParseSetCookie(line); err == nil && strings.HasPrefix(c.Name, prefix) && c.Value != "" {
				return c
			}
		}
		t.Fatalf("the answer %d set no %s cookie", resp.Code, prefix)
		return nil
	}
	page := map[string]string{"Accept": "text/html"}

	if resp := send(http.MethodGet, "/", nil); resp.Code != http.StatusUnauthorized {
		t.Fatalf("a client that is not opening a page got %d, want 401", resp.Code)
	}
	turnedAway := send(http.MethodGet, "/reports?week=3", page)
	signIn, err := url.Parse(turnedAway.Header().Get("Location"))
	if err != nil || turnedAway.Code != http.StatusFound || !strings.HasPrefix(signIn.String(), "http://127.0.0.1"+AppSignInPath+"?") {
		t.Fatalf("a browser without a sign-in got %d to %q, want a redirect to the dashboard", turnedAway.Code, signIn)
	}
	gate, state := cookie(turnedAway, gateCookiePrefix), signIn.Query().Get("state")

	if _, err := e.AppSignIn(ctx, outsider, signIn.Query().Get("host"), state); !errors.Is(err, identity.ErrForbidden) {
		t.Fatalf("signing in someone outside the workspace returned %v, want forbidden", err)
	}
	if _, err := e.AppSignIn(ctx, member, "elsewhere.example.test", state); !errors.Is(err, ErrNoApp) {
		t.Fatalf("signing in to a host the edge does not serve returned %v, want ErrNoApp", err)
	}
	if _, err := e.AppSignIn(ctx, viewer, signIn.Query().Get("host"), state); !errors.Is(err, ErrNoApp) {
		t.Fatalf("signing in a viewer who was not given the app returned %v, want ErrNoApp", err)
	}
	if _, err := pool.Exec(ctx, `
insert into app_viewers (workspace_id, user_id, app_id) select workspace_id, $1, id from apps`, viewer.User); err != nil {
		t.Fatal(err)
	}
	if _, err := e.AppSignIn(ctx, viewer, signIn.Query().Get("host"), state); err != nil {
		t.Fatalf("signing in a viewer who was given the app: %v", err)
	}
	back, err := e.AppSignIn(ctx, member, subdomain+".lazycloud.localhost:80@elsewhere.example.test", state)
	if err != nil {
		t.Fatal(err)
	}
	callback, err := url.Parse(back)
	if err != nil || callback.Host != host {
		t.Fatalf("the sign-in returns the browser to %q, want host %s", back, host)
	}

	if resp := send(http.MethodGet, callback.RequestURI(), page); resp.Code != http.StatusBadRequest {
		t.Fatalf("a code arriving in a browser that did not start the sign-in got %d, want 400", resp.Code)
	}
	signedIn := send(http.MethodGet, callback.RequestURI(), page, gate)
	if signedIn.Code != http.StatusSeeOther || signedIn.Header().Get("Location") != "/reports?week=3" {
		t.Fatalf("redeeming the code got %d to %q, want a redirect to the page first asked for", signedIn.Code, signedIn.Header().Get("Location"))
	}
	session := cookie(signedIn, appCookie)

	firstTab, secondTab := send(http.MethodGet, "/", page), send(http.MethodGet, "/", page)
	for _, tab := range []*httptest.ResponseRecorder{firstTab, secondTab} {
		at, err := url.Parse(tab.Header().Get("Location"))
		if err != nil {
			t.Fatal(err)
		}
		back, err := e.AppSignIn(ctx, member, host, at.Query().Get("state"))
		if err != nil {
			t.Fatal(err)
		}
		callback, err := url.Parse(back)
		if err != nil {
			t.Fatal(err)
		}
		if resp := send(http.MethodGet, callback.RequestURI(), page, cookie(firstTab, gateCookiePrefix), cookie(secondTab, gateCookiePrefix)); resp.Code != http.StatusSeeOther {
			t.Fatalf("one of two tabs signing in at once got %d, want its redirect", resp.Code)
		}
	}
	if resp := send(http.MethodGet, callback.RequestURI(), page, gate); resp.Code != http.StatusBadRequest {
		t.Fatalf("redeeming the code a second time got %d, want 400", resp.Code)
	}

	connectHost(t, e, machine)
	for name, header := range map[string]map[string]string{
		"posting":  {"Origin": "http://other-0123abcd.lazycloud.localhost:8082"},
		"framing":  {"Accept": "text/html", "Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "iframe"},
		"fetching": {"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "no-cors"},
	} {
		method := http.MethodGet
		if name == "posting" {
			method = http.MethodPost
		}
		if resp := send(method, "/", header, session); resp.Code != http.StatusForbidden {
			t.Fatalf("another app's page %s with the session got %d, want 403", name, resp.Code)
		}
	}
	if resp := send(http.MethodGet, "/", page, session); resp.Code != http.StatusOK {
		t.Fatalf("the signed-in member got %d, want 200", resp.Code)
	}
}
