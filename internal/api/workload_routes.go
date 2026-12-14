package api

import (
	"net/http"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/edge"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

func (s *server) workloadRoutes(mux *http.ServeMux) {
	for _, route := range []struct {
		kind      apitypes.WorkloadKind
		operation string
	}{{apitypes.WorkloadKindEndpoint, "InvokeEndpoint"}, {apitypes.WorkloadKindAsgi, "InvokeAsgi"}} {
		base := "/v1/workspaces/{workspace}/apps/{app}/workloads/" + string(route.kind) + "/{name}/invoke"
		handler := named(route.operation, s.authenticate(s.serveWorkload(route.kind)))
		mux.Handle(base, handler)
		mux.Handle(base+"/{path...}", handler)
	}
}

func (s *server) serveWorkload(kind apitypes.WorkloadKind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		app, name := r.PathValue("app"), r.PathValue("name")
		ws, err := s.authorizeWhileAccessLasts(r.Context(), r.PathValue("workspace"), identity.RoleViewer, app)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		stripCredentials(r)
		r.Header.Set("X-Forwarded-Prefix", edge.InvokePath(ws.Name, app, kind, name))
		s.owners.Edge.ServeWorkload(w, r, ws.ID, app, kind, name, r.PathValue("path"))
	}
}

func stripCredentials(r *http.Request) {
	r.Header.Del("Authorization")
	edge.DropCookies(r.Header, func(name string) bool { return name == SessionCookie })
}
