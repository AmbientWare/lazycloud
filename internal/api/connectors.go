package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

const (
	connectorPath             = "/mcp"
	connectorApprovalPath     = "/authorize"
	connectorTokenPath        = "/oauth/token" //nolint:gosec // A URL path, not a credential.
	connectorRegisterPath     = "/oauth/register"
	connectorResourceMetadata = "/.well-known/oauth-protected-resource"
	connectorServerMetadata   = "/.well-known/oauth-authorization-server"

	maxConnectorSignInBytes = 64 << 10
)

func (s *server) connectorRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET "+connectorResourceMetadata, s.connectorResource)
	mux.HandleFunc("GET "+connectorResourceMetadata+connectorPath, s.connectorResource)
	mux.HandleFunc("GET "+connectorServerMetadata, s.connectorAuthorizationServer)
	mux.HandleFunc("POST "+connectorRegisterPath, s.registerConnectorClient)
	mux.HandleFunc("POST "+connectorTokenPath, s.connectorToken)
	mux.Handle(connectorPath, s.connector())
}

func (s *server) connectorResource(w http.ResponseWriter, _ *http.Request) {
	apitypes.WriteJSON(w, http.StatusOK, map[string]any{
		"resource":                 s.cfg.PublicURL + connectorPath,
		"authorization_servers":    []string{s.cfg.PublicURL},
		"bearer_methods_supported": []string{"header"},
		"resource_name":            "LazyCloud",
	})
}

func (s *server) connectorAuthorizationServer(w http.ResponseWriter, _ *http.Request) {
	apitypes.WriteJSON(w, http.StatusOK, map[string]any{
		"issuer":                                         s.cfg.PublicURL,
		"authorization_endpoint":                         s.cfg.PublicURL + connectorApprovalPath,
		"token_endpoint":                                 s.cfg.PublicURL + connectorTokenPath,
		"registration_endpoint":                          s.cfg.PublicURL + connectorRegisterPath,
		"response_types_supported":                       []string{"code"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":               []string{"S256"},
		"token_endpoint_auth_methods_supported":          []string{"none"},
		"scopes_supported":                               []string{"offline_access"},
		"authorization_response_iss_parameter_supported": true,
	})
}

type clientRegistration struct {
	ClientName   string   `json:"client_name"`
	RedirectURIs []string `json:"redirect_uris"`
}

func (s *server) registerConnectorClient(w http.ResponseWriter, r *http.Request) {
	var registration clientRegistration
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxConnectorSignInBytes)).Decode(&registration); err != nil {
		writeConnectError(w, &identity.ConnectError{Code: identity.ConnectInvalidClientMetadata, Description: "the body must be a JSON client registration"})
		return
	}
	id, client, err := s.owners.Identity.RegisterConnectorClient(registration.ClientName, registration.RedirectURIs)
	if err != nil {
		s.connectFailed(w, r, err)
		return
	}
	apitypes.WriteJSON(w, http.StatusCreated, map[string]any{
		"client_id":                  id,
		"client_name":                client.Name,
		"redirect_uris":              client.RedirectURIs,
		"token_endpoint_auth_method": "none",
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
	})
}

func (s *server) connectorToken(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxConnectorSignInBytes)
	if err := r.ParseForm(); err != nil {
		writeConnectError(w, &identity.ConnectError{Code: identity.ConnectInvalidRequest, Description: "the body must be a form"})
		return
	}
	form := r.PostForm
	var (
		tokens identity.ConnectorTokens
		err    error
	)
	switch form.Get("grant_type") {
	case "authorization_code":
		tokens, err = s.owners.Identity.ExchangeConnectorCode(r.Context(), form.Get("client_id"), form.Get("code"), form.Get("redirect_uri"), form.Get("code_verifier"))
	case "refresh_token":
		tokens, err = s.owners.Identity.RefreshConnector(r.Context(), form.Get("client_id"), form.Get("refresh_token"))
	default:
		err = &identity.ConnectError{Code: identity.ConnectUnsupportedGrantType, Description: "grant_type must be authorization_code or refresh_token"}
	}
	if err != nil {
		s.connectFailed(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	apitypes.WriteJSON(w, http.StatusOK, map[string]any{
		"access_token":  tokens.AccessToken,
		"token_type":    "Bearer",
		"expires_in":    int(identity.ConnectorTokenLifetime.Seconds()),
		"refresh_token": tokens.RefreshToken,
	})
}

func (s *server) connectFailed(w http.ResponseWriter, r *http.Request, err error) {
	var refusal *identity.ConnectError
	if errors.As(err, &refusal) {
		writeConnectError(w, refusal)
		return
	}
	s.logger.ErrorContext(r.Context(), "connector request failed", "path", r.URL.Path, "error", err)
	apitypes.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
}

func writeConnectError(w http.ResponseWriter, refusal *identity.ConnectError) {
	status := http.StatusBadRequest
	if refusal.Code == identity.ConnectInvalidClient {
		status = http.StatusUnauthorized
	}
	w.Header().Set("Cache-Control", "no-store")
	apitypes.WriteJSON(w, status, map[string]string{"error": string(refusal.Code), "error_description": refusal.Description})
}

func connectorRequest(r apitypes.ConnectorRequest) identity.ConnectorRequest {
	return identity.ConnectorRequest{
		ClientID: r.ClientId, RedirectURI: r.RedirectUri, CodeChallenge: r.CodeChallenge,
		CodeChallengeMethod: r.CodeChallengeMethod, State: pick.Value(r.State),
	}
}

func (s *server) PreviewConnector(ctx context.Context, req PreviewConnectorRequestObject) (PreviewConnectorResponseObject, error) {
	p, err := s.principal(ctx)
	if err != nil {
		return nil, err
	}
	preview, err := s.owners.Identity.PreviewConnector(p, connectorRequest(*req.Body))
	if err != nil {
		return nil, err
	}
	return PreviewConnector200JSONResponse{ClientName: preview.ClientName, RedirectHost: preview.RedirectHost}, nil
}

func (s *server) ApproveConnector(ctx context.Context, req ApproveConnectorRequestObject) (ApproveConnectorResponseObject, error) {
	p, err := s.principal(ctx)
	if err != nil {
		return nil, err
	}
	b := req.Body
	redirect, err := s.owners.Identity.ApproveConnector(ctx, p, connectorRequest(apitypes.ConnectorRequest{
		ClientId: b.ClientId, RedirectUri: b.RedirectUri, CodeChallenge: b.CodeChallenge,
		CodeChallengeMethod: b.CodeChallengeMethod, State: b.State,
	}), b.Workspaces)
	if err != nil {
		return nil, err
	}
	return ApproveConnector201JSONResponse{RedirectUrl: redirect}, nil
}

func (s *server) ListConnectors(ctx context.Context, req ListConnectorsRequestObject) (ListConnectorsResponseObject, error) {
	p, err := s.principal(ctx)
	if err != nil {
		return nil, err
	}
	page, err := s.owners.Identity.ListConnectors(ctx, p, (*identity.ConnectorID)(req.Params.Cursor), pick.Or(req.Params.Limit, defaultLimit))
	if err != nil {
		return nil, err
	}
	out := ListConnectors200JSONResponse{Connectors: make([]apitypes.Connector, len(page.Connectors)), NextCursor: (*uuid.UUID)(page.Next)}
	for n, c := range page.Connectors {
		out.Connectors[n] = apitypes.Connector{
			Id: uuid.UUID(c.ID), ClientName: c.ClientName, Workspaces: c.Workspaces, CreatedAt: c.CreatedAt, RefreshedAt: c.RefreshedAt,
		}
	}
	return out, nil
}

func (s *server) RemoveConnector(ctx context.Context, req RemoveConnectorRequestObject) (RemoveConnectorResponseObject, error) {
	p, err := s.principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.owners.Identity.RemoveConnector(ctx, p, identity.ConnectorID(req.Connector)); err != nil {
		return nil, err
	}
	return RemoveConnector204Response{}, nil
}
