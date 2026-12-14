package api_test

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/api"
	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/identity/identitytest"
	"github.com/AmbientWare/lazycloud/internal/notifications"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

// net/http's cookie jar withholds Secure cookies over plain HTTP, so browser
// carries them by hand.
type browser struct {
	e       *env
	cookies map[string]string
	origin  string
}

func (e *env) browser() *browser {
	return &browser{e: e, cookies: map[string]string{}, origin: dashboardURL}
}

type answer struct {
	StatusCode int
	Header     http.Header
}

func (b *browser) do(method, path string, body any, out any) answer {
	b.e.t.Helper()
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			b.e.t.Fatal(err)
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(b.e.t.Context(), method, b.e.url+path, reader)
	if err != nil {
		b.e.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if b.origin != "" && method != http.MethodGet {
		req.Header.Set("Origin", b.origin)
	}
	for name, value := range b.cookies {
		req.AddCookie(&http.Cookie{Name: name, Value: value})
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		b.e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(resp.Body)
	for _, c := range resp.Cookies() {
		if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.Path != "/" {
			b.e.t.Fatalf("cookie %s attributes %+v", c.Name, c)
		}
		if c.MaxAge < 0 {
			delete(b.cookies, c.Name)
		} else {
			b.cookies[c.Name] = c.Value
		}
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			b.e.t.Fatalf("%s %s: decode %q: %v", method, path, data, err)
		}
	}
	return answer{StatusCode: resp.StatusCode, Header: resp.Header}
}

func (b *browser) signIn(returnTo string, account identitytest.Account) string {
	b.e.t.Helper()
	resp := b.do("GET", "/auth/start?return_to="+url.QueryEscape(returnTo), nil, nil)
	if resp.StatusCode != http.StatusFound || b.cookies["__Host-lazycloud_sign_in"] == "" {
		b.e.t.Fatalf("start: %d %v", resp.StatusCode, b.cookies)
	}
	code := "code-" + account.ID
	state := b.e.workos.Authorize(resp.Header.Get("Location"), code, account)
	resp = b.do("GET", "/auth/callback?code="+code+"&state="+url.QueryEscape(state), nil, nil)
	if resp.StatusCode != http.StatusSeeOther {
		b.e.t.Fatalf("callback: %d", resp.StatusCode)
	}
	if _, ok := b.cookies["__Host-lazycloud_sign_in"]; ok {
		b.e.t.Fatal("sign-in cookie not cleared")
	}
	return resp.Header.Get("Location")
}

func TestBrowserSessionAndDeviceLogin(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	b := e.browser()
	for path, want := range map[string]string{
		"/auth/start?return_to=//evil.test":  "/signin?error=invalid_return_to",
		"/auth/callback?error=access_denied": "/signin?error=access_denied",
		"/auth/callback?code=c&state=s":      "/signin?error=invalid_state",
	} {
		if resp := b.do("GET", path, nil, nil); resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != want {
			t.Errorf("%s: %d %s, want %s", path, resp.StatusCode, resp.Header.Get("Location"), want)
		}
	}
	dana := identitytest.Account{
		ID: "user_42", FirstName: "Dana", Email: "dana@example.com", Verified: true,
		WorkOSProviders: []string{"GoogleOAuth", "GitHubOAuth", "GitLabOAuth"},
	}
	landed := b.signIn("/activate?code=BCDF-GHJK", dana)
	if landed != "/activate?code=BCDF-GHJK" || b.cookies[api.SessionCookie] == "" {
		t.Fatalf("landed %q cookies %v", landed, b.cookies)
	}
	var me apitypes.Me
	if resp := b.do("GET", "/v1/me", nil, &me); resp.StatusCode != 200 || me.User.DisplayName != "Dana" ||
		len(me.Workspaces) != 1 || me.Workspaces[0].Name != "dana" || resp.Header.Get("X-Lazycloud-Recommended-Client-Version") != "9.9.9" {
		t.Fatalf("me: %d %+v", resp.StatusCode, me)
	}
	var linked apitypes.SignInProviders
	if resp := b.do("GET", "/v1/me/sign-in-providers", nil, &linked); resp.StatusCode != 200 ||
		!slices.Equal(linked.Providers, []apitypes.SignInProvider{apitypes.SignInProviderGithub, apitypes.SignInProviderGoogle, apitypes.SignInProviderOther}) {
		t.Fatalf("sign-in providers: %d %+v", resp.StatusCode, linked)
	}

	if resp := b.do("GET", "/auth/start?return_to=/w/dana/apps", nil, nil); resp.StatusCode != http.StatusSeeOther ||
		resp.Header.Get("Location") != "/w/dana/apps" {
		t.Fatalf("signed-in start: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	if resp := b.do("GET", "/auth/start?return_to=//evil.test", nil, nil); resp.Header.Get("Location") != "/signin?error=invalid_return_to" {
		t.Fatalf("signed-in start to another host: %s", resp.Header.Get("Location"))
	}

	cli := e.browser()
	var start apitypes.DeviceLogin
	if resp := cli.do("POST", "/v1/device-codes", map[string]string{"client_name": "cli@laptop"}, &start); resp.StatusCode != 201 {
		t.Fatalf("start: %d %+v", resp.StatusCode, start)
	}
	var poll apitypes.DeviceTokenResponse
	var apiErr apitypes.Error
	b.origin = "https://evil.test"
	if resp := b.do("POST", "/v1/device-codes/"+start.UserCode+"/approve", nil, &apiErr); resp.StatusCode != 403 {
		t.Fatalf("cross-origin approve: %d %+v", resp.StatusCode, apiErr)
	}
	b.origin = ""
	if resp := b.do("POST", "/v1/device-codes/"+start.UserCode+"/approve", nil, &apiErr); resp.StatusCode != 403 {
		t.Fatalf("approve without origin: %d", resp.StatusCode)
	}
	b.origin = dashboardURL
	var code apitypes.DeviceCode
	if resp := b.do("POST", "/v1/device-codes/"+start.UserCode+"/approve", nil, &code); resp.StatusCode != 200 || code.Status != apitypes.DeviceCodeStatusApproved {
		t.Fatalf("approve: %d %+v", resp.StatusCode, code)
	}
	if resp := cli.do("POST", "/v1/device-codes/token", map[string]string{"device_code": start.DeviceCode}, &poll); resp.StatusCode != 200 || poll.Status != apitypes.DeviceTokenStatusApproved || poll.Token == nil {
		t.Fatalf("approved poll: %d %+v", resp.StatusCode, poll)
	}
	var cliMe apitypes.Me
	if status := e.do("GET", "/v1/me", *poll.Token, nil, &cliMe); status != 200 || cliMe.User.Id != me.User.Id {
		t.Fatalf("device token me: %d %+v", status, cliMe)
	}

	if status := e.do("DELETE", "/v1/sessions/current", *poll.Token, nil, &apiErr); status != 401 {
		t.Fatalf("token sign-out: %d %+v", status, apiErr)
	}
	var signedOut apitypes.SignedOut
	if resp := b.do("DELETE", "/v1/sessions/current", nil, &signedOut); resp.StatusCode != 200 || b.cookies[api.SessionCookie] != "" ||
		signedOut.ContinueUrl == nil || e.workos.CheckedSignOutSession(*signedOut.ContinueUrl) != identitytest.SessionBegunBy("code-user_42") {
		t.Fatalf("sign out: %d %v %+v", resp.StatusCode, b.cookies, signedOut)
	}
	if resp := b.do("GET", "/v1/me", nil, &apiErr); resp.StatusCode != 401 || apiErr.Code != apitypes.Unauthenticated {
		t.Fatalf("after sign-out: %d %+v", resp.StatusCode, apiErr)
	}
	if status := e.do("GET", "/v1/me", *poll.Token, nil, nil); status != 200 {
		t.Fatalf("device token after sign-out: %d", status)
	}

	if _, err := e.pool.Exec(t.Context(), "update users set status = 'disabled' where workos_user_id = 'user_42'"); err != nil {
		t.Fatal(err)
	}
	resp := b.do("GET", "/auth/start", nil, nil)
	state := e.workos.Authorize(resp.Header.Get("Location"), "again", dana)
	if resp := b.do("GET", "/auth/callback?code=again&state="+url.QueryEscape(state), nil, nil); resp.Header.Get("Location") != "/signin?error=account_disabled" {
		t.Fatalf("a disabled account signs in: %s", resp.Header.Get("Location"))
	}
}

func TestResendWebhook(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if _, err := e.pool.Exec(t.Context(), `insert into email_outbox (recipient, subject, html, body_text, state, provider_message_id, settled_at)
		values ('a@example.com', 's', 'h', 't', 'sent', 're_1', now())`); err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"type":"email.bounced","created_at":"2026-09-30T12:00:00Z","data":{"email_id":"re_1","bounce":{"subType":"Suppressed","message":"on the suppression list"}}}`)
	send := func(body []byte, sign bool) int {
		req, err := http.NewRequestWithContext(t.Context(), "POST", e.url+"/webhooks/resend", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		key, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(webhookSecret, "whsec_"))
		mac := hmac.New(sha256.New, key)
		_, _ = fmt.Fprintf(mac, "msg_1.%s.%s", ts, body)
		signature := base64.StdEncoding.EncodeToString(mac.Sum(nil))
		if !sign {
			signature = base64.StdEncoding.EncodeToString([]byte("forged"))
		}
		req.Header.Set("svix-id", "msg_1")
		req.Header.Set("svix-timestamp", ts)
		req.Header.Set("svix-signature", "v1,old v1,"+signature)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if status := send(body, false); status != 400 {
		t.Fatalf("forged: %d", status)
	}
	refusal := e.warnings.String()
	if !strings.Contains(refusal, "level=WARN") || !strings.Contains(refusal, "delivery_id=msg_1") ||
		!strings.Contains(refusal, notifications.ErrBadSignature.Error()) {
		t.Fatalf("a refused delivery logged %q; want a warning naming the delivery and why it was refused", refusal)
	}
	var state, detail string
	var eventAt time.Time
	delayed := []byte(`{"type":"email.delivery_delayed","created_at":"2026-09-30T10:00:00Z","data":{"email_id":"re_1"}}`)
	if status := send(delayed, true); status != 204 {
		t.Fatalf("delayed: %d", status)
	}
	err := e.pool.QueryRow(t.Context(), "select state, last_error, delivery_event_at from email_outbox").Scan(&state, &detail, &eventAt)
	if err != nil || state != "sent" || detail != notifications.DetailDelayed || !eventAt.Equal(time.Date(2026, 9, 30, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("after a delay event the message is %s %q at %s, %v; want it sent with the delay and its time recorded", state, detail, eventAt, err)
	}
	if status := send(body, true); status != 204 {
		t.Fatalf("signed: %d", status)
	}
	if err := e.pool.QueryRow(t.Context(), "select state, last_error from email_outbox").Scan(&state, &detail); err != nil || state != "bounced" || !strings.Contains(detail, "on the suppression list") {
		t.Fatalf("recorded %s %q %v", state, detail, err)
	}
	older := bytes.Replace(body, []byte(`"email.bounced","created_at":"2026-09-30T12:00:00Z"`), []byte(`"email.delivered","created_at":"2026-09-30T11:00:00Z"`), 1)
	if status := send(older, true); status != 204 {
		t.Fatalf("older: %d", status)
	}
	if status := send([]byte(`{"type":"email.opened","created_at":"2026-09-30T13:00:00Z","data":{"email_id":"re_1"}}`), true); status != 204 {
		t.Fatalf("unknown type: %d", status)
	}
	if err := e.pool.QueryRow(t.Context(), "select state from email_outbox").Scan(&state); err != nil || state != "bounced" {
		t.Fatalf("after older event %s %v", state, err)
	}
}

func TestAViewerUsesTheirAppsAndChangesNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.deploy()
	e.deployApp("ledger")
	viewer := e.token("viewer@example.com", false)
	var me apitypes.Me
	if status := e.do("GET", "/v1/me", viewer, nil, &me); status != 200 {
		t.Fatalf("me: %d", status)
	}
	if _, err := e.pool.Exec(t.Context(), `insert into workspace_members (workspace_id, user_id, role)
		select id, $1, 'member' from workspaces where name = 'acme'`, me.User.Id); err != nil {
		t.Fatal(err)
	}
	member := "/v1/workspaces/acme/members/" + me.User.Id.String()
	var m apitypes.Member
	if status := e.do("PATCH", member, e.owner, apitypes.MemberRoleRequest{Role: apitypes.InvitationRoleViewer}, &m); status != 200 || m.Apps == nil || len(*m.Apps) != 0 {
		t.Fatalf("make viewer: %d %+v", status, m)
	}
	if status := e.do("PUT", member+"/apps", e.owner, apitypes.ViewerAppsRequest{Apps: []string{"reports"}}, &m); status != 200 || !slices.Equal(*m.Apps, []string{"reports"}) {
		t.Fatalf("give apps: %d %+v", status, m)
	}

	function := "/workloads/function/summarize_sales"
	raw := json.RawMessage(`{"args": [], "kwargs": {}}`)
	submit := apitypes.SubmitTasksRequest{Inputs: []apitypes.TaskInput{{Encoding: apitypes.TaskInputEncodingJson, Value: &raw}}}
	var hidden apitypes.SubmitTasksResponse
	if status := e.do("POST", "/v1/workspaces/acme/apps/reports"+function+"/tasks", e.owner, submit, &hidden); status != 201 {
		t.Fatalf("owner submit: %d", status)
	}
	var mine apitypes.SubmitTasksResponse
	if status := e.do("POST", "/v1/workspaces/acme/apps/reports"+function+"/tasks", viewer, submit, &mine); status != 201 {
		t.Fatalf("viewer submit: %d", status)
	}
	dependent := apitypes.SubmitTasksRequest{Inputs: []apitypes.TaskInput{{
		Encoding: apitypes.TaskInputEncodingJson, Value: &raw, DependsOn: &[]uuid.UUID{hidden.Tasks[0].Id},
	}}}
	spawned := apitypes.SubmitTasksRequest{Inputs: submit.Inputs, ParentTaskId: &hidden.Tasks[0].Id}
	var invoked apitypes.Invocation
	if status := e.do("POST", "/v1/workspaces/acme/apps/reports"+function+"/invoke?wait_seconds=0", viewer, raw, &invoked); status != 200 {
		t.Fatalf("viewer invoke: %d", status)
	}
	acme := identity.WorkspaceID(dbtest.One[uuid.UUID](t, e.pool, "select id from workspaces where name = 'acme'"))
	spawnedBy := func(parent uuid.UUID) string {
		t.Helper()
		tasks, err := e.execution.Submit(t.Context(), execution.SubmitRequest{
			Workspace: acme, App: "reports", Function: "summarize_sales", Parent: new(execution.TaskID(parent)),
			Inputs: []execution.TaskInput{{Payload: execution.Payload{Encoding: execution.EncodingJSON, Data: raw}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return "/tasks/" + tasks[0].ID.String()
	}

	var apps apitypes.AppPage
	if status := e.do("GET", "/v1/workspaces/acme/apps", viewer, nil, &apps); status != 200 || len(apps.Apps) != 1 || apps.Apps[0].Name != "reports" {
		t.Fatalf("apps: %d %+v", status, apps)
	}
	var workloads apitypes.WorkloadPage
	if status := e.do("GET", "/v1/workspaces/acme/workloads", viewer, nil, &workloads); status != 200 || len(workloads.Workloads) != 1 || workloads.Workloads[0].App != "reports" {
		t.Fatalf("workloads: %d %+v", status, workloads)
	}
	for token, wantHandler := range map[string]bool{e.owner: true, viewer: false} {
		var detail apitypes.WorkloadDetail
		if status := e.do("GET", "/v1/workspaces/acme/apps/reports"+function, token, nil, &detail); status != 200 ||
			(detail.Release.Spec.Handler != nil) != wantHandler || detail.Release.Url == nil {
			t.Fatalf("workload detail, handler shown %v: %d %+v", wantHandler, status, detail.Release)
		}
	}

	for _, op := range []struct {
		method, path string
		body         any
		want         int
	}{
		{"GET", "", nil, 200},
		{"GET", "/apps/reports", nil, 200},
		{"GET", "/apps/reports" + function, nil, 200},
		{"GET", "/tasks/" + mine.Tasks[0].Id.String(), nil, 200},
		{"GET", "/tasks/" + invoked.Task.Id.String(), nil, 200},
		{"GET", spawnedBy(mine.Tasks[0].Id), nil, 200},
		{"GET", spawnedBy(hidden.Tasks[0].Id), nil, 404},
		{"POST", "/tasks/wait", apitypes.WaitTasksRequest{TaskIds: []uuid.UUID{mine.Tasks[0].Id}}, 200},
		{"POST", "/tasks/" + mine.Tasks[0].Id.String() + "/cancel", nil, 200},

		{"GET", "/apps/ledger", nil, 404},
		{"GET", "/apps/ledger" + function, nil, 404},
		{"POST", "/apps/ledger" + function + "/tasks", submit, 404},
		{"POST", "/apps/ledger" + function + "/invoke", raw, 404},
		{"POST", "/apps/reports" + function + "/tasks", dependent, 404},
		{"POST", "/apps/reports" + function + "/tasks", spawned, 404},
		{"GET", "/tasks/" + hidden.Tasks[0].Id.String(), nil, 404},
		{"GET", "/tasks/" + hidden.Tasks[0].Id.String() + "/result", nil, 404},
		{"POST", "/tasks/" + hidden.Tasks[0].Id.String() + "/cancel", nil, 404},

		{"PATCH", "/apps/reports", apitypes.AppUpdate{Paused: true}, 403},
		{"DELETE", "/apps/reports", nil, 403},
		{"POST", "/apps/reports/deployment-plan", apitypes.DeploymentRequest{Workloads: []apitypes.WorkloadSpec{}}, 403},
		{"GET", "/apps/reports" + function + "/logs", nil, 403},
		{"GET", "/apps/reports/requests", nil, 403},
		{"GET", "/tasks", nil, 403},
		{"GET", "/tasks/" + mine.Tasks[0].Id.String() + "/logs", nil, 403},
		{"GET", "/containers", nil, 403},
		{"GET", "/secrets", nil, 403},
		{"GET", "/volumes", nil, 403},
		{"GET", "/databases", nil, 403},
		{"POST", "/databases", apitypes.CreateDatabaseRequest{Name: "orders", Size: "small", Engine: new(apitypes.Postgres)}, 403},
		{"GET", "/databases/options", nil, 403},
		{"PATCH", "/databases/" + uuid.NewString(), apitypes.UpdateDatabaseRequest{Size: new("small")}, 403},
		{"DELETE", "/databases/" + uuid.NewString(), nil, 403},
		{"POST", "/databases/" + uuid.NewString() + "/stop", nil, 403},
		{"POST", "/databases/" + uuid.NewString() + "/backups", nil, 403},
		{"DELETE", "/database-backups/" + uuid.NewString(), nil, 403},
		{"DELETE", "/memory-snapshots/" + uuid.NewString(), nil, 403},
		{"GET", "/members", nil, 403},
		{"GET", "/changes/stream", nil, 403},
		{"PUT", "/members/" + me.User.Id.String() + "/apps", apitypes.ViewerAppsRequest{Apps: []string{"ledger"}}, 403},
	} {
		var out json.RawMessage
		if status := e.do(op.method, "/v1/workspaces/acme"+op.path, viewer, op.body, &out); status != op.want {
			t.Errorf("%s %s: %d, want %d: %s", op.method, op.path, status, op.want, out)
		}
	}

	var waited apitypes.WaitTasksResponse
	wait := apitypes.WaitTasksRequest{TaskIds: []uuid.UUID{hidden.Tasks[0].Id}, WaitSeconds: new(30)}
	if status := e.do("POST", "/v1/workspaces/acme/tasks/wait", viewer, wait, &waited); status != 200 ||
		len(waited.Tasks) != 0 || !slices.Equal(waited.MissingTaskIds, wait.TaskIds) {
		t.Fatalf("waiting on a task out of reach: %d %+v", status, waited)
	}
	if status := e.do("PUT", member+"/apps", e.owner, apitypes.ViewerAppsRequest{Apps: []string{}}, &m); status != 200 {
		t.Fatalf("take apps: %d", status)
	}
	var apiErr apitypes.Error
	for _, path := range []string{"/apps/reports", "/tasks/" + mine.Tasks[0].Id.String()} {
		if status := e.do("GET", "/v1/workspaces/acme"+path, viewer, nil, &apiErr); status != 404 {
			t.Fatalf("%s after losing the app: %d %+v", path, status, apiErr)
		}
	}
}

func TestAStreamEndsWhenTheAccessThatOpenedItDoes(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.deploy()
	admin := e.token("admin@example.com", true)
	streams := map[string]string{
		"changes": "/changes/stream",
		"logs":    "/apps/reports/workloads/function/summarize_sales/logs?follow=true",
	}
	ends := map[string]func(t *testing.T, email string, user uuid.UUID) (method, path, token string, body any){
		"the member is removed": func(_ *testing.T, _ string, user uuid.UUID) (string, string, string, any) {
			return "DELETE", "/v1/workspaces/acme/members/" + user.String(), e.owner, nil
		},
		"the member becomes a viewer": func(_ *testing.T, _ string, user uuid.UUID) (string, string, string, any) {
			return "PATCH", "/v1/workspaces/acme/members/" + user.String(), e.owner, apitypes.MemberRoleRequest{Role: apitypes.InvitationRoleViewer}
		},
		"the account is disabled": func(_ *testing.T, _ string, user uuid.UUID) (string, string, string, any) {
			return "PATCH", "/v1/users/" + user.String(), admin, map[string]string{"status": "disabled"}
		},
		"the token is revoked": func(t *testing.T, email string, _ uuid.UUID) (string, string, string, any) {
			other, err := e.identity.CreateToken(t.Context(), email, "", "other")
			if err != nil {
				t.Fatal(err)
			}
			var tokens apitypes.TokenList
			if status := e.do("GET", "/v1/tokens", other, nil, &tokens); status != 200 {
				t.Fatalf("tokens: %d", status)
			}
			opened := slices.IndexFunc(tokens.Tokens, func(token apitypes.Token) bool { return token.Name == "test" })
			return "DELETE", "/v1/tokens/" + tokens.Tokens[opened].Id.String(), other, nil
		},
	}
	n := 0
	for ending, end := range ends {
		for stream, path := range streams {
			n++
			email := fmt.Sprintf("member-%d@example.com", n)
			t.Run(stream+" when "+ending, func(t *testing.T) {
				token, user := e.member(email)
				ended := e.follow("/v1/workspaces/acme"+path, token)
				method, target, by, body := end(t, email, user)
				if status := e.do(method, target, by, body, nil); status >= 300 {
					t.Fatalf("%s %s: %d", method, target, status)
				}
				streamEnds(t, ended)
			})
		}
	}
}

func (e *env) member(email string) (token string, user uuid.UUID) {
	e.t.Helper()
	token = e.token(email, false)
	var me apitypes.Me
	if status := e.do("GET", "/v1/me", token, nil, &me); status != 200 {
		e.t.Fatalf("me: %d", status)
	}
	dbtest.Exec(e.t, e.pool, `insert into workspace_members (workspace_id, user_id, role)
		select id, $1, 'member' from workspaces where name = 'acme'`, me.User.Id)
	return token, me.User.Id
}

func (e *env) follow(path, token string) <-chan struct{} {
	e.t.Helper()
	resp, err := e.send("GET", path, token, nil, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = resp.Body.Close() })
	if resp.StatusCode != http.StatusOK {
		e.t.Fatalf("open %s: %d", path, resp.StatusCode)
	}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		_, _ = io.Copy(io.Discard, resp.Body)
	}()
	return ended
}

func streamEnds(t *testing.T, ended <-chan struct{}) {
	t.Helper()
	select {
	case <-ended:
	case <-time.After(testkit.WaitLimit):
		t.Fatal("the stream outlived the access")
	}
}

func TestARemovedMemberKeepsNoStreamByTakingTheWorkspacesOldName(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	token, user := e.member("member@example.com")
	ended := e.follow("/v1/workspaces/acme/changes/stream", token)
	if status := e.do("PATCH", "/v1/workspaces/acme", token, apitypes.WorkspaceRequest{Name: "acme-moved"}, nil); status != 200 {
		t.Fatalf("rename: %d", status)
	}
	if status := e.do("POST", "/v1/workspaces", token, apitypes.WorkspaceRequest{Name: "acme"}, nil); status != 201 {
		t.Fatalf("take the old name: %d", status)
	}
	if status := e.do("DELETE", "/v1/workspaces/acme-moved/members/"+user.String(), e.owner, nil, nil); status != 204 {
		t.Fatalf("remove: %d", status)
	}
	streamEnds(t, ended)
}

func TestRenamingAWorkspaceLeavesItsOpenStreamsOpen(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	_, events := e.openStream(e.owner, "")
	var renamed apitypes.Workspace
	if status := e.do("PATCH", "/v1/workspaces/acme", e.owner, apitypes.WorkspaceRequest{Name: "acme-moved"}, &renamed); status != 200 {
		t.Fatalf("rename: %d", status)
	}
	dbtest.Exec(t, e.pool, "select pg_notify('lc_access', $1)", renamed.Id.String())
	if status := e.do("POST", "/v1/workspaces/acme-moved/volumes", e.owner, apitypes.CreateVolumeRequest{Name: "data"}, nil); status != 200 {
		t.Fatalf("create volume after rename: %d", status)
	}
	e.nextChange(events, apitypes.ChangeTopicStorageVolumes)
}

func TestAnOpenStreamOutlivesAnAccessCheckThatCouldNotBeMade(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	token, user := e.member("member@example.com")
	ended := e.follow("/v1/workspaces/acme/changes/stream", token)
	dbtest.Exec(t, e.pool, "alter table api_tokens rename to api_tokens_away")
	dbtest.Exec(t, e.pool, "delete from workspace_members where user_id = $1", user)
	dbtest.Exec(t, e.pool, "select pg_notify('lc_access', $1)", user.String())
	testkit.Await(t, "the check that could not be made", func() (string, bool) {
		logged := e.warnings.String()
		return logged, strings.Contains(logged, "access could not be checked")
	})
	select {
	case <-ended:
		t.Fatal("the stream ended on a check that could not be made")
	default:
	}
	dbtest.Exec(t, e.pool, "alter table api_tokens_away rename to api_tokens")
	streamEnds(t, ended)
}
