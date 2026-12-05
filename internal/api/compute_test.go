package api_test

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
)

func (e *env) get(path string) (int, []byte, http.Header) {
	e.t.Helper()
	resp, err := e.send(http.MethodGet, path, "", nil, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatal(err)
	}
	return resp.StatusCode, body, resp.Header
}

func (e *env) archive(version string, data []byte) string {
	e.t.Helper()
	dir := filepath.Join(e.distDir, version)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, compute.ArchiveName("amd64")), data, 0o600); err != nil {
		e.t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestAgentInstallsServePublishedReleaseArchives(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e := newEnv(t)
	data := make([]byte, 4096)
	_, _ = rand.Read(data)
	digest := e.archive("1.0.0", data)
	release := compute.AgentRelease{Version: "1.0.0", SHA256: map[string]string{"amd64": digest}}
	if err := e.compute.PublishAgentRelease(ctx, release); err != nil {
		t.Fatal(err)
	}
	if err := e.compute.PublishAgentRelease(ctx, compute.AgentRelease{Version: "1.0.0", SHA256: map[string]string{"amd64": strings.Repeat("0", 64)}}); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("republish 1.0.0 with another digest: %v, want Conflict", err)
	}

	status, script, _ := e.get("/install/agent")
	if status != 200 || !strings.Contains(string(script), `CONFIGURED_VERSION="1.0.0"`) ||
		!strings.Contains(string(script), `CONFIGURED_AMD64_SHA256="`+digest+`"`) {
		t.Fatalf("install script %d does not carry the target release:\n%.400s", status, script)
	}
	for _, path := range []string{"/install/agent/1.0.0/linux/amd64", "/install/agent/linux/amd64"} {
		status, body, header := e.get(path)
		if status != 200 || string(body) != string(data) || header.Get("X-Lazycloud-Agent-Version") != "1.0.0" {
			t.Fatalf("GET %s: %d, %d bytes, version %q", path, status, len(body), header.Get("X-Lazycloud-Agent-Version"))
		}
	}
	for path, want := range map[string]int{
		"/install/agent/2.0.0/linux/amd64":    404,
		"/install/agent/1.0.0/linux/arm64":    404,
		"/install/agent/1.0.0/darwin/amd64":   404,
		"/install/agent/..%2Fetc/linux/amd64": 404,
	} {
		if status, _, _ := e.get(path); status != want {
			t.Errorf("GET %s: %d, want %d", path, status, want)
		}
	}
}

func TestAccountComputeRefusesWorkspaceTokensAndForeignWorkspaces(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e := newEnv(t)
	restricted, err := e.identity.CreateToken(ctx, "owner@example.com", "acme", "ci")
	if err != nil {
		t.Fatal(err)
	}
	join := map[string]any{"name": "gpu-1", "workspaces": []string{"acme"}}
	for _, op := range []struct {
		method, path string
		body         any
	}{
		{"GET", "/v1/aws-connection", nil},
		{"POST", "/v1/aws-connection", map[string]any{"account_id": "111111111111"}},
		{"GET", "/v1/machines", nil},
		{"POST", "/v1/machines/join-command", join},
		{"DELETE", "/v1/machines/gpu-1", nil},
		{"GET", "/v1/compute/instances", nil},
		{"GET", "/v1/billing", nil},
		{"GET", "/v1/domains", nil},
		{"POST", "/v1/domains", map[string]string{"hostname": "api.example.com"}},
		{"DELETE", "/v1/domains/api.example.com", nil},
		{"PUT", "/v1/billing/preferences", apitypes.BillingPreferences{ReloadThresholdCents: 1000, ReloadAmountCents: 2000}},
	} {
		var apiErr apitypes.Error
		if status := e.do(op.method, op.path, restricted, op.body, &apiErr); status != 403 || apiErr.Code != apitypes.Forbidden {
			t.Errorf("%s %s with a workspace token: %d %+v, want 403", op.method, op.path, status, apiErr)
		}
	}
	if status := e.do("GET", "/v1/machines", e.owner, nil, nil); status != 200 {
		t.Fatalf("list machines with an account token: %d", status)
	}
	limit := int64(0)
	var account apitypes.BillingAccount
	if status := e.do("PUT", "/v1/billing/preferences", e.owner,
		apitypes.BillingPreferences{MonthlyUsageLimitNanos: &limit, ReloadThresholdCents: 1000, ReloadAmountCents: 2000}, &account); status != 200 ||
		account.UsageBudget.LimitNanos == nil || *account.UsageBudget.LimitNanos != 0 {
		t.Fatalf("an account token sets a $0 usage limit: %d %+v, want it kept as a limit", status, account.UsageBudget)
	}

	var apiErr apitypes.Error
	if err := e.compute.PublishAgentRelease(ctx, compute.AgentRelease{Version: "1.0.0", SHA256: map[string]string{"amd64": strings.Repeat("a", 64)}}); err != nil {
		t.Fatal(err)
	}
	if status := e.do("POST", "/v1/machines/join-command", e.outsider, join, &apiErr); status != 400 || apiErr.Code != apitypes.InvalidRequest {
		t.Fatalf("join serving a workspace the caller does not own: %d %+v, want 400", status, apiErr)
	}
	if status := e.do("POST", "/v1/machines/join-command", e.owner, join, nil); status != 201 {
		t.Fatalf("owner's join command: %d", status)
	}
}
