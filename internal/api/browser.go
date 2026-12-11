package api

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/AmbientWare/lazycloud/internal/edge"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

// Cookies. The __Host- prefix makes browsers refuse them unless they are
// Secure, host-only and for /, so a sibling subdomain cannot plant one.
// Browsers treat http://localhost as secure, so local development works.
const (
	SessionCookie = "__Host-lazycloud_session"
	signInCookie  = "__Host-lazycloud_sign_in"
)

const (
	signInStartPath   = "/auth/start"
	signInPagePath    = "/signin"
	signInDefaultPath = "/dashboard"
)

func (s *server) startSignIn(w http.ResponseWriter, r *http.Request) {
	returnTo := r.URL.Query().Get("return_to")
	if _, err := s.sessionPrincipal(r.Context(), sessionCookie(r)); err == nil {
		if identity.CheckReturnPath(returnTo) != nil {
			signInFailed(w, r, "invalid_return_to")
			return
		}
		if returnTo == "" {
			returnTo = signInDefaultPath
		}
		http.Redirect(w, r, returnTo, http.StatusSeeOther) //nolint:gosec // CheckReturnPath allows only a path on this origin.
		return
	}
	start, err := s.owners.Identity.BeginSignIn(returnTo)
	switch {
	case errors.Is(err, identity.ErrReturnPath):
		signInFailed(w, r, "invalid_return_to")
		return
	case errors.Is(err, identity.ErrSignInUnavailable):
		s.logger.ErrorContext(r.Context(), "sign-in is not configured: set LAZYCLOUD_WORKOS_CLIENT_ID and LAZYCLOUD_WORKOS_API_KEY")
		signInFailed(w, r, "provider_unavailable")
		return
	case err != nil:
		s.logger.ErrorContext(r.Context(), "start sign-in", "error", err)
		signInFailed(w, r, "provider_unavailable")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: signInCookie, Value: start.Cookie, Path: "/", MaxAge: int(identity.SignInTTL / time.Second),
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, start.AuthorizeURL, http.StatusFound)
}

func (s *server) completeSignIn(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	http.SetCookie(w, expiredCookie(signInCookie))
	if reason := query.Get("error"); reason != "" {
		s.logger.WarnContext(r.Context(), "workos returned a failed sign-in", "reason", reason, "description", query.Get("error_description"))
		signInFailed(w, r, "access_denied")
		return
	}
	cookie, err := r.Cookie(signInCookie)
	if err != nil {
		signInFailed(w, r, "invalid_state")
		return
	}
	session, err := s.owners.Identity.CompleteSignIn(r.Context(), cookie.Value, query.Get("state"), query.Get("code"))
	var provider *identity.WorkOSError
	switch {
	case errors.Is(err, identity.ErrSignInState):
		signInFailed(w, r, "invalid_state")
		return
	case errors.Is(err, identity.ErrAccountDisabled):
		signInFailed(w, r, "account_disabled")
		return
	case errors.As(err, &provider) && provider.Refused:
		s.logger.WarnContext(r.Context(), "workos refused sign-in", "error", err)
		signInFailed(w, r, "provider_refused")
		return
	case err != nil:
		s.logger.ErrorContext(r.Context(), "complete sign-in", "error", err)
		signInFailed(w, r, "provider_unavailable")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: SessionCookie, Value: session.Token, Path: "/", Expires: session.CookieExpiresAt,
		MaxAge: int(time.Until(session.CookieExpiresAt) / time.Second), HttpOnly: true, Secure: true,
		SameSite: http.SameSiteLaxMode,
	})
	target := session.ReturnTo
	if target == "" {
		target = signInDefaultPath
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func (s *server) signInToApp(w http.ResponseWriter, r *http.Request) {
	principal, err := s.sessionPrincipal(r.Context(), sessionCookie(r))
	if errors.Is(err, identity.ErrUnauthenticated) {
		http.Redirect(w, r, signInStartPath+"?return_to="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
		return
	}
	var target string
	if err == nil {
		query := r.URL.Query()
		target, err = s.owners.Edge.AppSignIn(r.Context(), principal, query.Get("host"), query.Get("state"))
	}
	switch {
	case errors.Is(err, edge.ErrNoApp):
		signInFailed(w, r, "app_not_found")
	case errors.Is(err, identity.ErrForbidden), errors.Is(err, identity.ErrNotFound):
		signInFailed(w, r, "app_forbidden")
	case err != nil:
		s.logger.ErrorContext(r.Context(), "sign in to app", "error", err)
		signInFailed(w, r, "provider_unavailable")
	default:
		http.Redirect(w, r, target, http.StatusSeeOther) //nolint:gosec // AppSignIn builds the address from a route the edge serves.
	}
}

func sessionCookie(r *http.Request) string {
	if cookie, err := r.Cookie(SessionCookie); err == nil {
		return cookie.Value
	}
	return ""
}

func (s *server) sessionPrincipal(ctx context.Context, session string) (identity.Principal, error) {
	if session == "" {
		return identity.Principal{}, identity.ErrUnauthenticated
	}
	return s.owners.Identity.AuthenticateSession(ctx, session)
}

func signInFailed(w http.ResponseWriter, r *http.Request, reason string) {
	http.Redirect(w, r, signInPagePath+"?error="+url.QueryEscape(reason), http.StatusSeeOther)
}

func expiredCookie(name string) *http.Cookie {
	return &http.Cookie{
		Name: name, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	}
}
