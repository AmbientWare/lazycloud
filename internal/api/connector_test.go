package api_test

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
)

type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

func (e *env) connect(workspaces ...string) *mcp.ClientSession {
	e.t.Helper()
	unauthenticated, err := e.send("POST", "/mcp", "", map[string]any{}, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	_ = unauthenticated.Body.Close()
	challenge := unauthenticated.Header.Get("WWW-Authenticate")
	if unauthenticated.StatusCode != 401 || !strings.Contains(challenge, dashboardURL+"/.well-known/oauth-protected-resource") {
		e.t.Fatalf("a call without a token: %d, challenge %q", unauthenticated.StatusCode, challenge)
	}
	var resource struct {
		Resource             string   `json:"resource"`
		AuthorizationServers []string `json:"authorization_servers"`
	}
	var issuer struct {
		Issuer               string   `json:"issuer"`
		TokenEndpoint        string   `json:"token_endpoint"`
		RegistrationEndpoint string   `json:"registration_endpoint"`
		ChallengeMethods     []string `json:"code_challenge_methods_supported"`
	}
	if e.do("GET", "/.well-known/oauth-protected-resource/mcp", "", nil, &resource); resource.Resource != dashboardURL+"/mcp" ||
		len(resource.AuthorizationServers) != 1 || resource.AuthorizationServers[0] != dashboardURL {
		e.t.Fatalf("resource metadata %+v", resource)
	}
	if e.do("GET", "/.well-known/oauth-authorization-server", "", nil, &issuer); issuer.Issuer != dashboardURL ||
		len(issuer.ChallengeMethods) != 1 || issuer.ChallengeMethods[0] != "S256" {
		e.t.Fatalf("authorization server metadata %+v", issuer)
	}
	path := func(endpoint string) string { return strings.TrimPrefix(endpoint, dashboardURL) }

	const redirect = "https://chat.example/callback"
	var client struct {
		ClientID string `json:"client_id"`
	}
	if status := e.do("POST", path(issuer.RegistrationEndpoint), "", map[string]any{
		"client_name": "Chat", "redirect_uris": []string{redirect}, "token_endpoint_auth_method": "none",
	}, &client); status != 201 || client.ClientID == "" {
		e.t.Fatalf("register: %d %+v", status, client)
	}
	const verifier = "a-code-verifier-of-at-least-forty-three-characters"
	digest := sha256.Sum256([]byte(verifier))
	var approved apitypes.ConnectorRedirect
	if status := e.do("POST", "/v1/connectors", e.owner, apitypes.ConnectorApproval{
		ClientId: client.ClientID, RedirectUri: redirect, CodeChallengeMethod: "S256",
		CodeChallenge: base64.RawURLEncoding.EncodeToString(digest[:]), Workspaces: workspaces,
	}, &approved); status != 201 {
		e.t.Fatalf("approve: %d", status)
	}
	back, err := url.Parse(approved.RedirectUrl)
	if err != nil {
		e.t.Fatal(err)
	}
	form := url.Values{
		"grant_type": {"authorization_code"}, "client_id": {client.ClientID}, "code": {back.Query().Get("code")},
		"redirect_uri": {redirect}, "code_verifier": {verifier},
	}
	exchange, err := http.NewRequestWithContext(e.t.Context(), http.MethodPost, e.url+path(issuer.TokenEndpoint), strings.NewReader(form.Encode()))
	if err != nil {
		e.t.Fatal(err)
	}
	exchange.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := http.DefaultClient.Do(exchange)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	var tokens struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		TokenType    string `json:"token_type"`
		ExpiresIn    int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &tokens); err != nil || resp.StatusCode != 200 || tokens.AccessToken == "" ||
		tokens.RefreshToken == "" || tokens.TokenType != "Bearer" || tokens.ExpiresIn <= 0 {
		e.t.Fatalf("token: %d %s %v", resp.StatusCode, body, err)
	}

	session, err := mcp.NewClient(&mcp.Implementation{Name: "chat", Version: "1"}, nil).Connect(e.t.Context(), &mcp.StreamableClientTransport{
		Endpoint: e.url + "/mcp", HTTPClient: &http.Client{Transport: bearer{tokens.AccessToken}}, DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = session.Close() })
	return session
}

func callTool[Out any](t *testing.T, session *mcp.ClientSession, name string, arguments any) (Out, string) {
	t.Helper()
	var out Out
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: arguments})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	text := result.Content[0].(*mcp.TextContent).Text
	if result.IsError {
		return out, text
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("%s answered %q: %v", name, text, err)
	}
	return out, ""
}

type deployedApp struct {
	Status    string `json:"status"`
	Workloads []struct {
		Kind, Name string
		URL        string `json:"url"`
	} `json:"workloads"`
}

func deployArguments(workspace string) map[string]any {
	arguments := map[string]any{
		"app":   "shop",
		"files": []map[string]string{{"path": "main.py", "content": "def total(prices):\n    return sum(prices)\n"}},
		"workloads": []map[string]any{{
			"kind": "function", "name": "total", "handler": "main:total",
			"resources": map[string]int{"cpu_millis": 1000, "memory_mib": 512},
		}},
	}
	if workspace != "" {
		arguments["workspace"] = workspace
	}
	return arguments
}

func TestAConnectorDeploysAndCallsCodeInItsWorkspace(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	session := e.connect("acme")

	deployed, refusal := callTool[deployedApp](t, session, "deploy", deployArguments(""))
	if refusal != "" || deployed.Status != "deployed" || len(deployed.Workloads) != 1 || deployed.Workloads[0].Name != "total" || deployed.Workloads[0].URL == "" {
		t.Fatalf("deploy = %+v, refusal %q", deployed, refusal)
	}
	var workloads apitypes.WorkloadPage
	if status := e.do("GET", "/v1/workspaces/acme/workloads?app=shop", e.owner, nil, &workloads); status != 200 || len(workloads.Workloads) != 1 {
		t.Fatalf("the owner sees the deploy as %d %+v", status, workloads)
	}
	listed, refusal := callTool[struct {
		Workloads []struct{ App, Name string }
	}](t, session, "list_workloads", map[string]any{})
	if refusal != "" || len(listed.Workloads) != 1 || listed.Workloads[0].App != "shop" {
		t.Fatalf("list_workloads = %+v, refusal %q", listed, refusal)
	}

	go e.runOnHost("42")
	type task struct {
		TaskID string `json:"task_id"`
		Status string
		Result json.RawMessage
	}
	called, refusal := callTool[task](t, session, "call_function", map[string]any{"app": "shop", "function": "total", "arguments": map[string]any{"prices": []int{40, 2}}})
	if refusal != "" || called.Status != "succeeded" || string(called.Result) != "42" {
		t.Fatalf("call_function = %+v, refusal %q", called, refusal)
	}
	if read, refusal := callTool[task](t, session, "get_task", map[string]any{"task_id": called.TaskID}); refusal != "" || read.Status != "succeeded" || string(read.Result) != "42" {
		t.Errorf("get_task = %+v, refusal %q", read, refusal)
	}
	if logs, refusal := callTool[struct{ Logs string }](t, session, "get_logs", map[string]any{"task_id": called.TaskID}); refusal != "" || !strings.Contains(logs.Logs, "summing") {
		t.Errorf("get_logs = %+v, refusal %q", logs, refusal)
	}
	if answer, refusal := callTool[struct{ Status int }](t, session, "send_request", map[string]any{"app": "shop", "kind": "endpoint", "name": "missing", "path": "/health"}); refusal != "" || answer.Status != 404 {
		t.Errorf("send_request to a workload that is not deployed = %+v, refusal %q", answer, refusal)
	}

	server := deployArguments("")
	server["workloads"] = []map[string]any{{
		"kind": "pod", "name": "web", "resources": map[string]int{"cpu_millis": 1000, "memory_mib": 512},
		"pod": map[string]any{"kind": "pod", "command": []string{"python", "-m", "http.server", "8080"}, "ports": map[string]int{"http": 8080}},
	}}
	if pod, refusal := callTool[deployedApp](t, session, "deploy", server); refusal != "" || len(pod.Workloads) != 1 || pod.Workloads[0].Kind != "pod" {
		t.Errorf("deploying a pod = %+v, refusal %q", pod, refusal)
	}
	if tasks, refusal := callTool[struct {
		Tasks []struct{ Function, Status string }
	}](t, session, "list_tasks", map[string]any{"app": "shop"}); refusal != "" ||
		len(tasks.Tasks) != 1 || tasks.Tasks[0].Function != "total" || tasks.Tasks[0].Status != "succeeded" {
		t.Errorf("list_tasks = %+v, refusal %q", tasks, refusal)
	}

	empty := deployArguments("")
	empty["workloads"] = []any{nil}
	if _, refusal := callTool[deployedApp](t, session, "deploy", empty); !strings.Contains(refusal, "invalid_request") {
		t.Errorf("a deploy with an empty workload answered %q", refusal)
	}
	invalid := deployArguments("")
	invalid["workloads"].([]map[string]any)[0]["resources"] = map[string]int{"cpu_millis": 1, "memory_mib": 512}
	if _, refusal := callTool[deployedApp](t, session, "deploy", invalid); !strings.Contains(refusal, "invalid_request") {
		t.Errorf("a deploy the API refuses answered %q", refusal)
	}

	if _, refusal := callTool[struct{ App string }](t, session, "delete_app", map[string]any{"app": "shop"}); refusal != "" {
		t.Fatalf("delete_app refused: %s", refusal)
	}
	if status := e.do("GET", "/v1/workspaces/acme/workloads?app=shop", e.owner, nil, &workloads); status != 200 || len(workloads.Workloads) != 0 {
		t.Errorf("after delete_app the owner sees %d %+v", status, workloads)
	}
}

func TestAConnectorActsOnlyInTheWorkspacesItsPersonApproved(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	for _, name := range []string{"second", "third"} {
		if _, err := e.identity.CreateWorkspace(ctx, name, "owner@example.com"); err != nil {
			t.Fatal(err)
		}
	}
	session := e.connect("acme", "second")

	if _, refusal := callTool[deployedApp](t, session, "deploy", deployArguments("")); !strings.Contains(refusal, "name a workspace") {
		t.Errorf("a deploy that names none of two workspaces answered %q", refusal)
	}
	if deployed, refusal := callTool[deployedApp](t, session, "deploy", deployArguments("second")); refusal != "" || deployed.Status != "deployed" {
		t.Errorf("a deploy to the second approved workspace = %+v, refusal %q", deployed, refusal)
	}
	for _, workspace := range []string{"third", "missing"} {
		if _, refusal := callTool[deployedApp](t, session, "deploy", deployArguments(workspace)); !strings.Contains(refusal, "forbidden") {
			t.Errorf("a deploy to workspace %s answered %q", workspace, refusal)
		}
	}
	var workloads apitypes.WorkloadPage
	if status := e.do("GET", "/v1/workspaces/third/workloads", e.owner, nil, &workloads); status != 200 || len(workloads.Workloads) != 0 {
		t.Errorf("the other workspace has %d %+v", status, workloads)
	}
}
