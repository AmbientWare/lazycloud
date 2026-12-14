package edge

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

const (
	cloudflareCreated = `{"success":true,"errors":[],"messages":[],"result":{"id":"0d89c70d-ad9f-4843-b99f-6cc0252067e9",` +
		`"hostname":"shop.example.com","ssl":{"id":"0d89c70d-ad9f-4843-b99f-6cc0252067e9","type":"dv","method":"http",` +
		`"status":"initializing","settings":{},"bundle_method":"ubiquitous","wildcard":false},"status":"pending",` +
		`"ownership_verification":{"type":"txt","name":"_cf-custom-hostname.shop.example.com","value":"5cc07c04-ea62-4a5a-95f0-419334a875a4"},` +
		`"ownership_verification_http":{"http_url":"http://shop.example.com/.well-known/cf-custom-hostname-challenge/0d89c70d-ad9f-4843-b99f-6cc0252067e9",` +
		`"http_body":"5cc07c04-ea62-4a5a-95f0-419334a875a4"},"created_at":"2026-12-10T06:12:44.204Z"}}`
	cloudflareAuthenticationError = `{"success":false,"errors":[{"code":10000,"message":"Authentication error"}],"messages":[],"result":null}`
)

type cloudflareCall struct {
	method, path, authorization, hostname string
}

func TestDomainRegistrationAsksTheProviderOnItsZoneAndARefusedCredentialRegistersNothing(t *testing.T) {
	t.Parallel()
	const zone, token = "023e105f4ecef8ad9ca31a8372d0c353", "platform-domains-token"
	cases := []struct {
		name       string
		status     int
		body       string
		registered bool
	}{
		{name: "accepted", status: http.StatusOK, body: cloudflareCreated, registered: true},
		{name: "credential refused", status: http.StatusForbidden, body: cloudflareAuthenticationError},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			var calls []cloudflareCall
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Hostname string `json:"hostname"`
				}
				raw, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(raw, &body)
				mu.Lock()
				calls = append(calls, cloudflareCall{r.Method, r.URL.Path, r.Header.Get("Authorization"), body.Hostname})
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(c.status)
				_, _ = io.WriteString(w, c.body)
			}))
			t.Cleanup(provider.Close)

			pool := dbtest.New(t)
			e := newTestEdgeConfig(t, pool, Config{
				Domains: NewCloudflare(provider.URL, zone, token), RequestFlush: RequestFlush, MissReloadInterval: MissReloadInterval,
			})
			dbtest.NewWorkspace(t, pool, "ws")
			dbtest.OwnWorkspaces(t, pool)
			user := identity.UserID(dbtest.One[uuid.UUID](t, pool, "select user_id from billing_accounts"))

			_, err := e.RegisterDomain(t.Context(), user, "Shop.Example.com.")
			mu.Lock()
			got := calls
			mu.Unlock()
			want := cloudflareCall{http.MethodPost, "/zones/" + zone + "/custom_hostnames", "Bearer " + token, "shop.example.com"}
			if len(got) != 1 || got[0] != want {
				t.Fatalf("the provider received %+v; want one %+v", got, want)
			}
			if c.registered {
				if err != nil {
					t.Fatalf("register: %v", err)
				}
			} else if code := apitypes.CodeOf(err); err == nil || code == apitypes.Internal {
				t.Fatalf("register with the provider refusing the credential = %v (%s); want a typed refusal, not an internal error", err, code)
			}
			_, err = e.GetDomain(t.Context(), user, "shop.example.com")
			if registered := err == nil; registered != c.registered || (!registered && apitypes.CodeOf(err) != apitypes.NotFound) {
				t.Fatalf("reading the domain after registering = %v; want registered %v", err, c.registered)
			}
		})
	}
}
