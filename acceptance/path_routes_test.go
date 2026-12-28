//go:build hostruntime

package acceptance

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/AmbientWare/lazycloud/internal/api"
	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

const dashboardOrigin = "http://127.0.0.1"

func (p *platform) session() string {
	p.t.Helper()
	token := "lcs_acceptance-" + p.t.Name()
	if _, err := p.pool.Exec(p.t.Context(), `
insert into sessions (user_id, token_hash, expires_at)
select id, $1, now() + interval '1 hour' from users where email = 'dev@lazycloud.test'`, identity.HashToken(token)); err != nil {
		p.t.Fatal(err)
	}
	return token
}

func (p *platform) browser(method, path, session, body string, origin bool) *http.Response {
	p.t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(p.t.Context(), method, p.api+path, reader)
	if err != nil {
		p.t.Fatal(err)
	}
	req.AddCookie(&http.Cookie{Name: api.SessionCookie, Value: session})
	req.AddCookie(&http.Cookie{Name: "theme", Value: "dark"})
	if origin {
		req.Header.Set("Origin", dashboardOrigin)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	return resp
}

func readAll(t *testing.T, resp *http.Response) string {
	t.Helper()
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// The dashboard reaches deployed endpoints and web apps same-origin on the
// API host with its session: the workload sees neither credential, streams
// stream, and another workspace's path is refused.
func TestWorkloadsAnswerOnTheAPIHostWithTheSession(t *testing.T) {
	t.Parallel()
	p := startPlatform(t)
	source := p.upload(map[string]string{"app.py": endpointApp, "web.py": asgiApp})
	p.deploy("api_demo", endpointSpec(source, "count_words", "app:count_words", "/word-count", apitypes.HttpMethodPOST))
	p.deploy("web", asgiSpec(source, "service", "web:service", 8))
	session := p.session()

	var detail apitypes.WorkloadDetail
	if status := p.apiCall(http.MethodGet, "/v1/workspaces/ws/apps/api_demo/workloads/endpoint/count_words", nil, &detail); status != http.StatusOK || detail.Http == nil {
		t.Fatalf("describe: %d", status)
	}
	endpoint := *detail.Http
	resp := p.browser(http.MethodPost, endpoint.InvokePath+"/word-count", session, `{"text": "one two three"}`, true)
	if body := readAll(t, resp); resp.StatusCode != http.StatusOK || body != `{"words": 3}` || resp.Header.Get("X-Request-Id") == "" {
		t.Fatalf("POST %s with the session: %d %s", endpoint.InvokePath, resp.StatusCode, body)
	}
	resp = p.browser(http.MethodPost, endpoint.InvokePath+"/word-count", session, `{"text": "a"}`, false)
	if readAll(t, resp); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("POST without the dashboard origin: %d", resp.StatusCode)
	}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, p.api+endpoint.InvokePath+"/word-count", strings.NewReader("{}"))
	anonymous, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if readAll(t, anonymous); anonymous.StatusCode != http.StatusUnauthorized {
		t.Fatalf("POST without a credential: %d", anonymous.StatusCode)
	}

	base := "/v1/workspaces/ws/apps/web/workloads/web/service/invoke"
	resp = p.browser(http.MethodGet, base+"/headers", session, "", false)
	body := readAll(t, resp)
	var seen struct {
		Headers map[string]string `json:"headers"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal([]byte(body), &seen) != nil {
		t.Fatalf("GET headers with the session: %d %s", resp.StatusCode, body)
	}
	if strings.Contains(seen.Headers["cookie"], api.SessionCookie) || seen.Headers["cookie"] != "theme=dark" ||
		seen.Headers["authorization"] != "" || seen.Headers["x-forwarded-prefix"] != base {
		t.Fatalf("the app saw %v", seen.Headers)
	}
	if status, _, body := p.apiRaw(http.MethodGet, base+"/headers"); status != http.StatusOK || strings.Contains(body, p.token) {
		t.Fatalf("GET headers with a token: %d %s", status, body)
	}
	own := p.describe("web", apitypes.WorkloadKindWeb, "service").Url
	status, _, body := p.call(http.MethodGet, own+"/headers", "")
	seen.Headers = nil
	if status != http.StatusOK || json.Unmarshal([]byte(body), &seen) != nil {
		t.Fatalf("GET headers on the app's own host: %d %s", status, body)
	}
	host := strings.TrimPrefix(own, "http://")
	if seen.Headers["authorization"] != "" || seen.Headers["host"] != host || seen.Headers["x-forwarded-host"] != host ||
		seen.Headers["x-forwarded-proto"] != "http" || !strings.HasPrefix(seen.Headers["x-forwarded-for"], "127.0.0.1") {
		t.Fatalf("the app on its own host saw %v", seen.Headers)
	}

	events := p.browser(http.MethodGet, base+"/events", session, "", false)
	heldEvents(t, events.Body, func() {
		resp := p.browser(http.MethodGet, base+"/proceed", session, "", false)
		if readAll(t, resp); resp.StatusCode != http.StatusOK {
			t.Fatalf("let the events go on: %d", resp.StatusCode)
		}
	})
	_ = events.Body.Close()

	dbtest.NewWorkspace(t, p.pool, "other")
	resp = p.browser(http.MethodGet, "/v1/workspaces/other/apps/web/workloads/web/service/invoke/headers", session, "", false)
	if readAll(t, resp); resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusNotFound {
		t.Fatalf("another workspace's path: %d", resp.StatusCode)
	}
}

func (p *platform) apiRaw(method, path string) (int, http.Header, string) {
	p.t.Helper()
	req, err := http.NewRequestWithContext(p.t.Context(), method, p.api+path, nil)
	if err != nil {
		p.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+p.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, readAll(p.t, resp)
}
