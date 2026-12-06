package api

import (
	"net/http"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/edge"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

func (s *server) workloadRoutes(mux *http.ServeMux) {
	for _, kind := range []apitypes.WorkloadKind{apitypes.WorkloadKindEndpoint, apitypes.WorkloadKindAsgi} {
		base := "/v1/workspaces/{workspace}/apps/{app}/workloads/" + string(kind) + "/{name}/invoke"
		handler := s.authenticate(s.serveWorkload(kind))
		mux.Handle(base, handler)
		mux.Handle(base+"/{path...}", handler)
	}
}

func (s *server) serveWorkload(kind apitypes.WorkloadKind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ws, err := s.workspace(r.Context(), r.PathValue("workspace"), identity.RoleViewer)
		app, name := r.PathValue("app"), r.PathValue("name")
		if err == nil {
			err = ws.Apps.Require(app)
		}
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
