package edge

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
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

func TestDomainRegistrationAsksTheProviderOnItsZoneAndARefusedOneRegistersNothing(t *testing.T) {
	t.Parallel()
	const zone, token = "023e105f4ecef8ad9ca31a8372d0c353", "platform-domains-token"
	cases := []struct {
		name       string
		status     int
		body       string
		freePlan   bool
		registered bool
		refusal    apitypes.ErrorCode
	}{
		{name: "accepted", status: http.StatusOK, body: cloudflareCreated, registered: true},
		{name: "credential refused", status: http.StatusForbidden, body: cloudflareAuthenticationError, refusal: apitypes.Unavailable},
		{name: "a Free plan", freePlan: true, status: http.StatusOK, body: cloudflareCreated, refusal: apitypes.PaymentRequired},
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

			var logged bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logged, &slog.HandlerOptions{Level: slog.LevelError}))
			pool := dbtest.New(t)
			e := newTestEdgeConfig(t, pool, Config{
				Domains: NewCloudflare(provider.URL, zone, token, logger),
			})
			dbtest.NewWorkspace(t, pool, "ws")
			dbtest.OwnWorkspaces(t, pool)
			user := identity.UserID(dbtest.One[uuid.UUID](t, pool, "select user_id from billing_accounts"))
			if c.freePlan {
				dbtest.Exec(t, pool, "update billing_accounts set complimentary_since = null")
			}

			_, err := e.RegisterDomain(t.Context(), user, "Shop.Example.com.")
			mu.Lock()
			got := calls
			mu.Unlock()
			want := []cloudflareCall{{http.MethodPost, "/zones/" + zone + "/custom_hostnames", "Bearer " + token, "shop.example.com"}}
			if c.freePlan {
				want = nil
			}
			if !slices.Equal(got, want) {
				t.Fatalf("the provider received %+v; want %+v", got, want)
			}
			if c.registered && err != nil {
				t.Fatalf("register: %v", err)
			}
			if !c.registered && apitypes.CodeOf(err) != c.refusal {
				t.Fatalf("register = %v (%s); want %s", err, apitypes.CodeOf(err), c.refusal)
			}
			if errorLogged := logged.Len() > 0; errorLogged != (c.refusal == apitypes.Unavailable) {
				t.Fatalf("error-level log %q; want one only when the provider refuses the credential", logged.String())
			}
			_, err = e.GetDomain(t.Context(), user, "shop.example.com")
			if registered := err == nil; registered != c.registered || (!registered && apitypes.CodeOf(err) != apitypes.NotFound) {
				t.Fatalf("reading the domain after registering = %v; want registered %v", err, c.registered)
			}
		})
	}
}
