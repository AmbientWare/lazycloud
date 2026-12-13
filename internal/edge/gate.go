package edge

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

// The __Host- prefix keeps another workload's subdomain from planting either
// cookie.
const (
	// AppSignInPath is the dashboard route that calls AppSignIn.
	AppSignInPath = "/auth/app"
	gatePath      = "/.lazycloud/signin"
	appCookie     = "__Host-lazycloud_app"
	// Each sign-in a browser starts keeps its own cookie, named by its
	// state, so two tabs opening the app do not end each other's.
	gateCookiePrefix = "__Host-lazycloud_gate_"
)

const gateExpired = "the sign-in expired; open the app again"

var errCrossOrigin = errors.New("a signed-in browser request must come from this app's own pages")

func (e *Edge) admit(w http.ResponseWriter, r *http.Request, target *workload) (*http.Request, *identity.Hold) {
	if r.URL.Path == gatePath {
		e.completeGate(w, r)
		return nil, nil
	}
	held, hold, err := e.authorize(r, target)
	if err == nil {
		return held, hold
	}
	if errors.Is(err, identity.ErrUnauthenticated) && opensPage(r) {
		e.startGate(w, r)
		return nil, nil
	}
	e.fail(w, r, err)
	return nil, nil
}

func opensPage(r *http.Request) bool {
	return r.Method == http.MethodGet && r.Header.Get("Authorization") == "" && r.Header.Get("Upgrade") == "" &&
		strings.Contains(r.Header.Get("Accept"), "text/html")
}

// Workloads of other workspaces answer on sibling subdomains, which browsers
// count as the same site, so SameSite does not keep their pages from sending
// this host's cookie.
func (e *Edge) fromOwnPage(r *http.Request) bool {
	if origin := r.Header.Get("Origin"); origin != "" {
		return origin == e.urls.scheme+"://"+r.Host
	}
	switch r.Header.Get("Sec-Fetch-Site") {
	case "", "same-origin", "none":
		return true
	}
	return r.Method == http.MethodGet && r.Header.Get("Sec-Fetch-Mode") == "navigate" && r.Header.Get("Sec-Fetch-Dest") == "document"
}

func isGateCookie(name string) bool {
	return name == appCookie || strings.HasPrefix(name, gateCookiePrefix)
}

func (e *Edge) startGate(w http.ResponseWriter, r *http.Request) {
	state, err := identity.RandomSecret(32)
	if err != nil {
		e.fail(w, r, err)
		return
	}
	returnTo := r.URL.RequestURI()
	if identity.CheckReturnPath(returnTo) != nil {
		returnTo = "/"
	}
	http.SetCookie(w, &http.Cookie{
		Name: gateCookiePrefix + state, Value: base64.RawURLEncoding.EncodeToString([]byte(returnTo)), Path: "/",
		MaxAge: int(identity.SignInTTL / time.Second), HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	})
	query := url.Values{"host": {r.Host}, "state": {state}}
	http.Redirect(w, r, e.identity.PublicURL()+AppSignInPath+"?"+query.Encode(), http.StatusFound)
}

// AppSignIn returns where to send the browser of p, signed in at the
// dashboard, to finish signing in to the workload at host: that host's
// gatePath with a one-time code. host and state come from the browser, so
// the address is rebuilt from the route host resolves to. It fails with
// ErrNoApp when no workload requiring authorization answers on host or its
// app is outside a viewer's reach, and with identity's refusal when p cannot
// reach the workload's workspace.
func (e *Edge) AppSignIn(ctx context.Context, p identity.Principal, host, state string) (string, error) {
	workspace, app, origin, err := e.gated(ctx, host)
	if err != nil {
		return "", err
	}
	ws, err := e.identity.AuthorizeWorkspaceRole(ctx, p, workspace, identity.RoleViewer)
	if err != nil {
		return "", err
	}
	if ws.Apps.Require(app) != nil {
		return "", ErrNoApp
	}
	if p.Session == nil {
		return "", identity.ErrUnauthenticated
	}
	code, err := e.identity.BeginAppSession(ctx, *p.Session, hostName(host))
	if err != nil {
		return "", err
	}
	return origin + gatePath + "?" + url.Values{"code": {code}, "state": {state}}.Encode(), nil
}

var ErrNoApp = errors.New("no app that requires sign-in answers on this host")

func (e *Edge) gated(ctx context.Context, host string) (workspace, app, origin string, err error) {
	label, under := e.urls.hostLabel(host)
	if strings.ContainsFunc(label, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' && r != '.'
	}) {
		return "", "", "", ErrNoApp
	}
	authorized := false
	if id, port, ok := portLabel(label); under && ok {
		t, err := e.resolvePod(ctx, id, port)
		if errors.Is(err, errNoRoute) || errors.Is(err, errPortNotExposed) {
			return "", "", "", ErrNoApp
		}
		if err != nil {
			return "", "", "", err
		}
		workspace, app, authorized = t.workspaceName, t.app, t.authorized()
	} else {
		t, err := e.resolveLabel(ctx, label, under)
		if errors.Is(err, errNoRoute) {
			return "", "", "", ErrNoApp
		}
		if err != nil {
			return "", "", "", err
		}
		workspace, app, authorized = t.workload.workspaceName, t.workload.app, t.authorized
	}
	if !authorized {
		return "", "", "", ErrNoApp
	}
	if under {
		label = e.urls.host(label)
	}
	return workspace, app, e.urls.build(label, ""), nil
}

func (e *Edge) completeGate(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	state := query.Get("state")
	cookie, err := r.Cookie(gateCookiePrefix + state)
	if err != nil || state == "" {
		apitypes.WriteError(w, http.StatusBadRequest, apitypes.InvalidRequest, gateExpired)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: cookie.Name, Path: "/", MaxAge: -1, HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
	returnTo, err := base64.RawURLEncoding.DecodeString(cookie.Value)
	if err != nil || identity.CheckReturnPath(string(returnTo)) != nil {
		apitypes.WriteError(w, http.StatusBadRequest, apitypes.InvalidRequest, gateExpired)
		return
	}
	session, err := e.identity.RedeemAppSession(r.Context(), query.Get("code"), hostName(r.Host))
	if errors.Is(err, identity.ErrUnauthenticated) {
		apitypes.WriteError(w, http.StatusBadRequest, apitypes.InvalidRequest, gateExpired)
		return
	}
	if err != nil {
		e.fail(w, r, err)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: appCookie, Value: session.Token, Path: "/", Expires: session.ExpiresAt,
		MaxAge: int(time.Until(session.ExpiresAt) / time.Second), HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, string(returnTo), http.StatusSeeOther) //nolint:gosec // CheckReturnPath allows only a path on this origin.
}
