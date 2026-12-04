// Package identitytest plays WorkOS at the sign-in provider boundary for
// sign-in tests.
package identitytest

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
)

// Client credentials the stub accepts.
const (
	ClientID = "client_test"
	APIKey   = "sk_test_key"
)

// Account is a WorkOS user the stub signs in.
type Account struct {
	ID        string
	FirstName string
	LastName  string
	Email     string
	Verified  bool
	// Refuse makes the code exchange answer that the code is invalid.
	Refuse          bool
	WorkOSProviders []string
}

// WorkOS redeems a code only with the PKCE verifier whose challenge the
// authorize URL carried. It answers as the WorkOS API did when recorded
// against a staging environment: a successful authentication is HTTP 200
// with the user object, where absent names and pictures are null; a
// rejected code or verifier is HTTP 400 with error invalid_grant, as is a
// code redeemed a second time; wrong client credentials are HTTP 400 with
// error invalid_client. The access token is a JWT whose sid claim names the
// session, and the hosted sign-out is a GET to
// /user_management/sessions/logout with session_id and return_to. Asking for a
// user's identities was recorded for the failures only: a wrong API key is
// HTTP 401 with message Unauthorized and an unknown user is HTTP 404 with
// code entity_not_found. The list itself, a bare array of idp_id, type and
// provider, is the API reference's example.
type WorkOS struct {
	t               *testing.T
	URL             string
	redirectURI     string
	signedOutURL    string
	mu              sync.Mutex
	accountByCode   map[string]Account
	challengeByCode map[string]string
	accountByID     map[string]Account
}

func NewWorkOS(t *testing.T, publicURL string) *WorkOS {
	w := &WorkOS{t: t, redirectURI: publicURL + "/auth/callback", signedOutURL: publicURL + "/", accountByCode: map[string]Account{}, challengeByCode: map[string]string{}, accountByID: map[string]Account{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /user_management/authenticate", w.authenticate)
	mux.HandleFunc("GET /user_management/users/{id}/identities", w.identities)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	w.URL = server.URL
	return w
}

func (w *WorkOS) authenticate(rw http.ResponseWriter, r *http.Request) {
	var body struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
		GrantType    string `json:"grant_type"`
		Code         string `json:"code"`
		CodeVerifier string `json:"code_verifier"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(rw, "bad body", http.StatusBadRequest)
		return
	}
	refuse := func(reason, description string) {
		apitypes.WriteJSON(rw, http.StatusBadRequest, map[string]string{"error": reason, "error_description": description})
	}
	switch {
	case body.ClientID != ClientID:
		refuse("invalid_client", "Invalid client id.")
		return
	case body.ClientSecret != APIKey:
		refuse("invalid_client", "Invalid client secret.")
		return
	}
	w.mu.Lock()
	account, ok := w.accountByCode[body.Code]
	challenge := w.challengeByCode[body.Code]
	w.mu.Unlock()
	if !ok || account.Refuse || body.GrantType != "authorization_code" {
		refuse("invalid_grant", "The code '"+body.Code+"' has expired or is invalid.")
		return
	}
	sum := sha256.Sum256([]byte(body.CodeVerifier))
	if challenge != base64.RawURLEncoding.EncodeToString(sum[:]) {
		refuse("invalid_grant", "Invalid code verifier.")
		return
	}
	w.mu.Lock()
	delete(w.accountByCode, body.Code)
	w.mu.Unlock()
	apitypes.WriteJSON(rw, http.StatusOK, map[string]any{
		"user": map[string]any{
			"object": "user", "id": account.ID, "email": account.Email, "email_verified": account.Verified,
			"first_name": nullable(account.FirstName), "last_name": nullable(account.LastName),
			"name": nil, "profile_picture_url": nil, "last_sign_in_at": nil, "locale": nil, "external_id": nil,
		},
		"access_token": accessToken(SessionBegunBy(body.Code)), "refresh_token": "refresh-" + body.Code,
		"authentication_method": "Password",
	})
}

func (w *WorkOS) identities(rw http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	w.mu.Lock()
	account, ok := w.accountByID[id]
	w.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+APIKey {
		apitypes.WriteJSON(rw, http.StatusUnauthorized, map[string]string{"message": "Unauthorized"})
		return
	}
	if !ok {
		apitypes.WriteJSON(rw, http.StatusNotFound, map[string]string{
			"message": "User not found: '" + id + "'.", "code": "entity_not_found", "entity_id": id,
		})
		return
	}
	identities := make([]map[string]string, len(account.WorkOSProviders))
	for n, provider := range account.WorkOSProviders {
		identities[n] = map[string]string{"idp_id": provider + "-" + account.ID, "type": "OAuth", "provider": provider}
	}
	apitypes.WriteJSON(rw, http.StatusOK, identities)
}

func SessionBegunBy(code string) string { return "session_" + code }

func accessToken(session string) string {
	part := func(v any) string {
		data, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(data)
	}
	return part(map[string]string{"alg": "RS256", "typ": "JWT"}) + "." + part(map[string]string{"sid": session}) + ".signature"
}

func (w *WorkOS) CheckedSignOutSession(signOutURL string) string {
	w.t.Helper()
	parsed, err := url.Parse(signOutURL)
	if err != nil {
		w.t.Fatal(err)
	}
	q := parsed.Query()
	if !strings.HasPrefix(signOutURL, w.URL+"/user_management/sessions/logout?") || q.Get("return_to") != w.signedOutURL {
		w.t.Fatalf("sign-out URL %s", signOutURL)
	}
	return q.Get("session_id")
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// Authorize plays the person signing in on the hosted page: it checks the
// authorize URL, issues code for account and returns the state WorkOS sends
// back.
func (w *WorkOS) Authorize(authorizeURL, code string, account Account) (state string) {
	w.t.Helper()
	parsed, err := url.Parse(authorizeURL)
	if err != nil {
		w.t.Fatal(err)
	}
	q := parsed.Query()
	if !strings.HasPrefix(authorizeURL, w.URL+"/user_management/authorize?") || q.Get("client_id") != ClientID ||
		q.Get("response_type") != "code" || q.Get("provider") != "authkit" ||
		q.Get("code_challenge_method") != "S256" || q.Get("redirect_uri") != w.redirectURI {
		w.t.Fatalf("authorize URL %s", authorizeURL)
	}
	w.mu.Lock()
	w.accountByCode[code] = account
	w.accountByID[account.ID] = account
	w.challengeByCode[code] = q.Get("code_challenge")
	w.mu.Unlock()
	return q.Get("state")
}
