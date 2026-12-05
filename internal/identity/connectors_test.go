package identity

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/url"
	"slices"
	"testing"
)

const hostRedirect = "https://chat.example/callback"

type connectorHost struct {
	f        *fixture
	clientID string
	verifier string
}

func newConnectorHost(f *fixture, redirects ...string) connectorHost {
	f.t.Helper()
	id, _, err := f.id.RegisterConnectorClient("Chat", redirects)
	if err != nil {
		f.t.Fatal(err)
	}
	return connectorHost{f: f, clientID: id, verifier: "verifier-" + id[len(id)-8:]}
}

func (h connectorHost) request(redirect string) ConnectorRequest {
	challenge := sha256.Sum256([]byte(h.verifier))
	return ConnectorRequest{
		ClientID: h.clientID, RedirectURI: redirect, CodeChallengeMethod: "S256", State: "state-1",
		CodeChallenge: base64.RawURLEncoding.EncodeToString(challenge[:]),
	}
}

func (h connectorHost) approvedCode(p Principal, redirect string, workspaces ...string) string {
	h.f.t.Helper()
	target, err := h.f.id.ApproveConnector(h.f.t.Context(), p, h.request(redirect), workspaces)
	if err != nil {
		h.f.t.Fatal(err)
	}
	parsed, err := url.Parse(target)
	if err != nil {
		h.f.t.Fatal(err)
	}
	query := parsed.Query()
	if query.Get("state") != "state-1" || query.Get("iss") != publicURL || parsed.Host != "chat.example" && parsed.Hostname() != "127.0.0.1" {
		h.f.t.Fatalf("redirect %s does not return the host its state and this issuer", target)
	}
	return query.Get("code")
}

func connectCode(err error) ConnectErrorCode {
	var refusal *ConnectError
	if errors.As(err, &refusal) {
		return refusal.Code
	}
	return ""
}

func TestAConnectorReachesOnlyTheWorkspacesItsPersonApproved(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	owner := f.account("owner@example.com", false)
	for _, name := range []string{"approved", "second", "other"} {
		if _, err := f.id.CreateWorkspace(ctx, name, "owner@example.com"); err != nil {
			t.Fatal(err)
		}
	}
	host := newConnectorHost(f, hostRedirect)

	if _, err := f.id.ApproveConnector(ctx, f.tokenPrincipal("owner@example.com", "approved"), host.request(hostRedirect), []string{"approved"}); err == nil {
		t.Fatal("a workspace token approved a connector")
	}
	f.account("outsider@example.com", false)
	if _, err := f.id.ApproveConnector(ctx, f.tokenPrincipal("outsider@example.com", ""), host.request(hostRedirect), []string{"approved"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("a non-member approved a connector for the workspace: %v", err)
	}

	tokens, err := f.id.ExchangeConnectorCode(ctx, host.clientID, host.approvedCode(owner, hostRedirect, "approved", "second"), hostRedirect, host.verifier)
	if err != nil {
		t.Fatal(err)
	}
	p, err := f.id.Authenticate(ctx, tokens.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"approved", "second"} {
		if _, err := f.id.AuthorizeWorkspace(ctx, p, name); err != nil {
			t.Fatalf("the connector cannot reach workspace %s: %v", name, err)
		}
	}
	if reachable, err := f.id.Workspaces(ctx, p); err != nil || len(reachable) != 2 {
		t.Fatalf("the connector lists workspaces %+v, %v", reachable, err)
	}
	if _, err := f.id.AuthorizeWorkspace(ctx, p, "other"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("the connector reached a workspace nobody approved: %v", err)
	}
	if _, err := f.id.ApproveConnector(ctx, p, host.request(hostRedirect), []string{"approved"}); err == nil {
		t.Fatal("a connector's token approved another connector")
	}
}

func TestAConnectorCodeWorksOnceForItsClientRedirectAndVerifier(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	owner := f.account("owner@example.com", false)
	if _, err := f.id.CreateWorkspace(ctx, "acme", "owner@example.com"); err != nil {
		t.Fatal(err)
	}
	host := newConnectorHost(f, hostRedirect, "https://chat.example/other")
	thief := newConnectorHost(f, hostRedirect)

	for name, exchange := range map[string]func(code string) error{
		"another client": func(code string) error {
			_, err := f.id.ExchangeConnectorCode(ctx, thief.clientID, code, hostRedirect, host.verifier)
			return err
		},
		"another redirect URI": func(code string) error {
			_, err := f.id.ExchangeConnectorCode(ctx, host.clientID, code, "https://chat.example/other", host.verifier)
			return err
		},
		"the wrong verifier": func(code string) error {
			_, err := f.id.ExchangeConnectorCode(ctx, host.clientID, code, hostRedirect, "guess")
			return err
		},
	} {
		code := host.approvedCode(owner, hostRedirect, "acme")
		if err := exchange(code); connectCode(err) != ConnectInvalidGrant {
			t.Errorf("%s exchanged the code: %v", name, err)
		}
		if _, err := f.id.ExchangeConnectorCode(ctx, host.clientID, code, hostRedirect, host.verifier); connectCode(err) != ConnectInvalidGrant {
			t.Errorf("the code still worked after %s tried it: %v", name, err)
		}
	}

	code := host.approvedCode(owner, hostRedirect, "acme")
	if _, err := f.id.ExchangeConnectorCode(ctx, host.clientID, code, hostRedirect, host.verifier); err != nil {
		t.Fatal(err)
	}
	if _, err := f.id.ExchangeConnectorCode(ctx, host.clientID, code, hostRedirect, host.verifier); connectCode(err) != ConnectInvalidGrant {
		t.Errorf("the code worked twice: %v", err)
	}
}

func TestRefreshingAConnectorReplacesBothTokensAndAReplayEndsIt(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	owner := f.account("owner@example.com", false)
	if _, err := f.id.CreateWorkspace(ctx, "acme", "owner@example.com"); err != nil {
		t.Fatal(err)
	}
	host := newConnectorHost(f, hostRedirect)
	first, err := f.id.ExchangeConnectorCode(ctx, host.clientID, host.approvedCode(owner, hostRedirect, "acme"), hostRedirect, host.verifier)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := f.id.RefreshConnector(ctx, newConnectorHost(f, hostRedirect).clientID, first.RefreshToken); connectCode(err) != ConnectInvalidGrant {
		t.Fatalf("another client refreshed the connector: %v", err)
	}
	second, err := f.id.RefreshConnector(ctx, host.clientID, first.RefreshToken)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.id.Authenticate(ctx, first.AccessToken); !errors.Is(err, ErrUnauthenticated) {
		t.Errorf("the replaced access token still works: %v", err)
	}
	if _, err := f.id.Authenticate(ctx, second.AccessToken); err != nil {
		t.Errorf("the new access token does not work: %v", err)
	}
	third, err := f.id.RefreshConnector(ctx, host.clientID, second.RefreshToken)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.id.RefreshConnector(ctx, host.clientID, first.RefreshToken); connectCode(err) != ConnectInvalidGrant {
		t.Errorf("the replaced refresh token worked again: %v", err)
	}
	if _, err := f.id.Authenticate(ctx, third.AccessToken); !errors.Is(err, ErrUnauthenticated) {
		t.Errorf("a replayed refresh token left the connector open: %v", err)
	}
}

func TestRemovingAConnectorEndsItsTokens(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	owner := f.account("owner@example.com", false)
	outsider := f.account("outsider@example.com", false)
	if _, err := f.id.CreateWorkspace(ctx, "acme", "owner@example.com"); err != nil {
		t.Fatal(err)
	}
	host := newConnectorHost(f, hostRedirect)
	tokens, err := f.id.ExchangeConnectorCode(ctx, host.clientID, host.approvedCode(owner, hostRedirect, "acme"), hostRedirect, host.verifier)
	if err != nil {
		t.Fatal(err)
	}
	page, err := f.id.ListConnectors(ctx, owner, nil, 10)
	if err != nil || len(page.Connectors) != 1 || page.Connectors[0].ClientName != "Chat" || !slices.Equal(page.Connectors[0].Workspaces, []string{"acme"}) {
		t.Fatalf("the owner's connectors = %+v, %v", page, err)
	}
	if listed, err := f.id.ListTokens(ctx, owner, true, nil, 10); err != nil || len(listed.Tokens) != 1 {
		t.Fatalf("the connector's token is listed among the owner's own: %+v, %v", listed, err)
	}
	id := page.Connectors[0].ID

	if err := f.id.RemoveConnector(ctx, outsider, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another account removed the connector: %v", err)
	}
	if err := f.id.RemoveConnector(ctx, owner, id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.id.Authenticate(ctx, tokens.AccessToken); !errors.Is(err, ErrUnauthenticated) {
		t.Errorf("the removed connector's access token still works: %v", err)
	}
	if _, err := f.id.RefreshConnector(ctx, host.clientID, tokens.RefreshToken); connectCode(err) != ConnectInvalidGrant {
		t.Errorf("the removed connector refreshed: %v", err)
	}
}

func TestConnectorRequestsAreRefusedUnlessTheClientRegisteredThem(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	owner := f.account("owner@example.com", false)
	if _, err := f.id.CreateWorkspace(t.Context(), "acme", "owner@example.com"); err != nil {
		t.Fatal(err)
	}

	for _, redirect := range []string{"http://chat.example/callback", "https://chat.example/callback#fragment", "custom://callback", "https://user@chat.example/"} {
		if _, _, err := f.id.RegisterConnectorClient("Chat", []string{redirect}); connectCode(err) != ConnectInvalidRedirectURI {
			t.Errorf("registered redirect URI %s: %v", redirect, err)
		}
	}

	host := newConnectorHost(f, hostRedirect, "http://127.0.0.1/callback")
	if code := host.approvedCode(owner, "http://127.0.0.1:49152/callback", "acme"); code == "" {
		t.Error("a loopback redirect on another port got no code")
	}
	forged := host.request(hostRedirect)
	forged.ClientID = host.clientID[:len(host.clientID)-2] + "AA"
	weak := host.request(hostRedirect)
	weak.CodeChallengeMethod = "plain"
	for name, tc := range map[string]struct {
		request ConnectorRequest
		want    ConnectErrorCode
	}{
		"an unregistered redirect URI":        {host.request("https://evil.example/callback"), ConnectInvalidRequest},
		"a loopback redirect on a new path":   {host.request("http://127.0.0.1:49152/other"), ConnectInvalidRequest},
		"a client id the server did not sign": {forged, ConnectInvalidClient},
		"a plain code challenge":              {weak, ConnectInvalidRequest},
	} {
		if _, err := f.id.PreviewConnector(owner, tc.request); connectCode(err) != tc.want {
			t.Errorf("%s previewed: %v", name, err)
		}
		if _, err := f.id.ApproveConnector(t.Context(), owner, tc.request, []string{"acme"}); connectCode(err) != tc.want {
			t.Errorf("%s was approved: %v", name, err)
		}
	}
}
