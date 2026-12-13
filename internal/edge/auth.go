package edge

import (
	"context"
	"net/http"
	"strings"

	"github.com/AmbientWare/lazycloud/internal/identity"
)

func bearerToken(r *http.Request) string {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

func (e *Edge) authorize(r *http.Request, w *workload) (*http.Request, *identity.Hold, error) {
	token := bearerToken(r)
	authenticate := func(ctx context.Context) (identity.Principal, error) { return e.identity.Authenticate(ctx, token) }
	if token == "" {
		cookie, err := r.Cookie(appCookie)
		if err != nil || cookie.Value == "" {
			return nil, nil, identity.ErrUnauthenticated
		}
		if !e.fromOwnPage(r) {
			return nil, nil, errCrossOrigin
		}
		host := hostName(r.Host)
		authenticate = func(ctx context.Context) (identity.Principal, error) {
			return e.identity.AuthenticateAppSession(ctx, cookie.Value, host)
		}
	}
	p, err := authenticate(r.Context())
	if err != nil {
		return nil, nil, err
	}
	ws, err := e.identity.AuthorizeWorkspaceRole(r.Context(), p, w.workspaceName, identity.RoleViewer)
	if err == nil && ws.ID != w.workspace {
		err = identity.ErrForbidden
	}
	if err == nil {
		err = ws.Apps.Require(w.app)
	}
	if err != nil {
		return nil, nil, err
	}
	ctx, held := identity.NewHold(r.Context(), authenticate)
	e.identity.WhileAccessLasts(ctx, held, e.listener, e.logger, p, ws.ID, identity.RoleViewer, w.app)
	return r.WithContext(ctx), held, nil
}
