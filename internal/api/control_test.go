package api_test

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"testing"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

func TestControlRoutesAuthorizeValidateAndRoute(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	release := e.deploy().Releases[0]
	var apiErr apitypes.Error
	var apps apitypes.AppPage
	if status := e.do("GET", "/v1/workspaces/acme/apps?state=active", e.owner, nil, &apps); status != 200 || len(apps.Apps) != 1 {
		t.Fatalf("apps: %d %+v", status, apps)
	}
	var app apitypes.App
	if status := e.do("PATCH", "/v1/workspaces/acme/apps/"+apps.Apps[0].Id.String(), e.owner, apitypes.AppUpdate{Paused: true}, &app); status != 200 || app.State != apitypes.AppStatePaused {
		t.Fatalf("pause by id: %d %+v", status, app)
	}
	fnPath := "/v1/workspaces/acme/apps/reports/workloads/function/summarize_sales/tasks"
	raw := json.RawMessage(`{"args": [], "kwargs": {}}`)
	submit := apitypes.SubmitTasksRequest{Inputs: []apitypes.TaskInput{{Value: raw}}}
	if status := e.do("PATCH", "/v1/workspaces/acme/apps/reports", e.owner, apitypes.AppUpdate{Paused: false}, &app); status != 200 || app.State != apitypes.AppStateActive {
		t.Fatalf("resume: %d %+v", status, app)
	}
	if status := e.do("GET", "/v1/workspaces/acme/apps/Not-A-Name", e.owner, nil, &apiErr); status != http.StatusBadRequest {
		t.Fatalf("malformed app ref: %d %+v", status, apiErr)
	}

	var submitted apitypes.SubmitTasksResponse
	if status := e.do("POST", fnPath, e.owner, submit, &submitted); status != 201 {
		t.Fatalf("submit: %d %+v", status, submitted)
	}
	task := submitted.Tasks[0]
	var page apitypes.TaskPage
	if status := e.do("GET", "/v1/workspaces/acme/tasks?app=reports&limit=1", e.owner, nil, &page); status != 200 ||
		len(page.Tasks) != 1 || page.Tasks[0].Id != task.Id {
		t.Fatalf("tasks: %d %+v", status, page)
	}
	if status := e.do("GET", "/v1/workspaces/acme/tasks?cursor=nope", e.owner, nil, &apiErr); status != http.StatusBadRequest {
		t.Fatalf("bad cursor: %d %+v", status, apiErr)
	}
	var cancelled apitypes.CancelTasksResponse
	if status := e.do("POST", "/v1/workspaces/acme/tasks/cancel", e.owner,
		apitypes.CancelTasksRequest{TaskIds: []uuid.UUID{task.Id}}, &cancelled); status != 200 || len(cancelled.Cancelled) != 1 {
		t.Fatalf("stop: %d %+v", status, cancelled)
	}
	var rerun apitypes.Task
	if status := e.do("POST", "/v1/workspaces/acme/tasks/"+task.Id.String()+"/rerun", e.owner, nil, &rerun); status != 201 || rerun.Id == task.Id {
		t.Fatalf("rerun: %d %+v", status, rerun)
	}
	if by := dbtest.One[*string](t, e.pool, "select u.email from tasks t left join users u on u.id = t.submitted_by where t.id = $1", rerun.Id); by == nil || *by != "owner@example.com" {
		t.Fatalf("the rerun was started by %v, want who asked for it", by)
	}

	var workloads apitypes.WorkloadPage
	if status := e.do("GET", "/v1/workspaces/acme/workloads?app=reports&kind=function", e.owner, nil, &workloads); status != 200 || len(workloads.Workloads) != 1 {
		t.Fatalf("workloads: %d %+v", status, workloads)
	}
	deployment := "/v1/workspaces/acme/apps/reports/workloads/function/summarize_sales"
	var detail apitypes.WorkloadDetail
	if status := e.do("GET", deployment, e.owner, nil, &detail); status != 200 || detail.Workload.Id != workloads.Workloads[0].Id ||
		detail.Release.Spec.Handler == nil || detail.Http != nil {
		t.Fatalf("describe: %d %+v", status, detail)
	}
	for where, url := range map[string]*string{"the release": detail.Release.Url, "the workload": detail.Workload.Url, "the list": workloads.Workloads[0].Url} {
		if release.Url == nil || url == nil || *url != *release.Url {
			t.Fatalf("deploy names the function's URL %v and %s names %v", release.Url, where, url)
		}
	}
	for _, other := range []string{"/v1/workspaces/acme/apps/reports/workloads/endpoint/summarize_sales", "/v1/workspaces/acme/apps/reports/workloads/function/other"} {
		if status := e.do("GET", other, e.owner, nil, &apiErr); status != http.StatusNotFound {
			t.Fatalf("describe %s: %d %+v", other, status, apiErr)
		}
	}
	var containers apitypes.ContainerPage
	if status := e.do("GET", "/v1/workspaces/acme/containers?live=true&workload_id="+detail.Workload.Id.String(), e.owner, nil, &containers); status != 200 {
		t.Fatalf("workload containers: %d %+v", status, containers)
	}
	var versions apitypes.VersionPage
	if status := e.do("GET", deployment+"/versions", e.owner, nil, &versions); status != 200 || len(versions.Versions) != 1 {
		t.Fatalf("versions: %d %+v", status, versions)
	}
	var started apitypes.Workload
	if status := e.do("POST", deployment+"/start", e.owner, apitypes.StartWorkloadRequest{Version: new(3)}, &apiErr); status != http.StatusNotFound {
		t.Fatalf("start on a missing version: %d %+v", status, apiErr)
	}
	if status := e.do("POST", deployment+"/start", e.owner, nil, &started); status != 200 || started.State != apitypes.WorkloadStateActive {
		t.Fatalf("start without a body: %d %+v", status, started)
	}
	resp, err := e.send("POST", deployment+"/start", e.owner, nil, http.Header{"Content-Type": {"application/json"}})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("start with an empty JSON body: %v %v", resp, err)
	}
	_ = resp.Body.Close()
	resp, err = e.send("GET", deployment+"/logs?tail=5", e.owner, nil, nil)
	if err != nil || resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/x-ndjson" {
		t.Fatalf("workload logs: %v %v", resp, err)
	}
	_ = resp.Body.Close()
	if status := e.do("GET", "/v1/workspaces/acme/containers/"+task.Id.String()+"/logs", e.owner, nil, &apiErr); status != http.StatusNotFound {
		t.Fatalf("logs of an unknown container: %d %+v", status, apiErr)
	}
	var deleted apitypes.App
	if status := e.do("DELETE", "/v1/workspaces/acme/apps/reports", e.owner, nil, &deleted); status != 200 || deleted.State != apitypes.AppStateDeleted {
		t.Fatalf("delete app: %d %+v", status, deleted)
	}
	if status := e.do("GET", "/v1/workspaces/acme/apps", e.owner, nil, &apps); status != 200 || len(apps.Apps) != 0 {
		t.Fatalf("apps after delete: %d %+v", status, apps)
	}
}

func TestRefusedDeploysAnswerWithTheirGatesCode(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var catalog apitypes.PricingCatalog
	if status := e.do("GET", "/v1/pricing", "", nil, &catalog); status != http.StatusOK {
		t.Fatalf("pricing: %d", status)
	}
	var soon, needsCard apitypes.GpuType
	for _, rate := range catalog.GpuRates {
		switch {
		case !rate.Enabled && soon == "":
			soon = apitypes.GpuType(rate.GpuType)
		case rate.Enabled && needsCard == "" && !slices.Contains(catalog.NoPaymentMethod.GpuTypes, rate.GpuType):
			needsCard = apitypes.GpuType(rate.GpuType)
		}
	}
	base := e.deploy().Releases[0].Spec
	var apiErr apitypes.Error
	if soon != "" {
		unoffered := base
		unoffered.Resources.Gpu = &[]apitypes.GpuType{soon}
		status := e.do("POST", "/v1/workspaces/acme/apps/reports/deployments", e.owner,
			apitypes.DeploymentRequest{Workloads: []apitypes.WorkloadSpec{unoffered}}, &apiErr)
		if status != http.StatusBadRequest || apiErr.Code != apitypes.Unsupported || apiErr.Refusals == nil ||
			len(*apiErr.Refusals) != 1 || (*apiErr.Refusals)[0].Gate != apitypes.GpuUnavailable {
			t.Fatalf("an unoffered GPU model: %d %+v", status, apiErr)
		}
	}
	if needsCard == "" {
		return
	}

	if _, err := e.pool.Exec(t.Context(), `update billing_accounts set complimentary_since = null
		where user_id = (select id from users where email = 'owner@example.com')`); err != nil {
		t.Fatal(err)
	}
	refused := base
	refused.Resources.Gpu = &[]apitypes.GpuType{needsCard}
	refused.Secrets = &[]apitypes.SecretName{"MISSING_TOKEN"}
	want := map[apitypes.DeploymentGate]bool{apitypes.GpuModel: true, apitypes.MissingSecrets: true}
	apiErr = apitypes.Error{}
	status := e.do("POST", "/v1/workspaces/acme/apps/reports/deployments", e.owner,
		apitypes.DeploymentRequest{Workloads: []apitypes.WorkloadSpec{refused}}, &apiErr)
	got := map[apitypes.DeploymentGate]bool{}
	for _, r := range pick.Value(apiErr.Refusals) {
		if r.Name != refused.Name || r.Message == "" || r.Remedy == "" {
			t.Errorf("refusal %+v", r)
		}
		got[r.Gate] = true
	}
	if status != http.StatusPaymentRequired || apiErr.Code != apitypes.PaymentRequired || !maps.Equal(got, want) {
		t.Fatalf("a deploy the plan and the workspace refuse: %d %s %v, want 402 with %v", status, apiErr.Code, got, want)
	}
}

func TestOnlyAContainerThatCanStillStartInvitesARetry(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	release := e.deploy().Releases[0]
	container := dbtest.One[uuid.UUID](t, e.pool, `
insert into containers (workspace_id, release_id, workload_id, state, slots, cpu_millis, memory_bytes)
select w.id, r.id, r.workload_id, 'pending', 1, 1000, 1 << 28 from releases r, workspaces w
where r.id = $1 and w.name = 'acme' returning id`, release.Id)
	processes := "/v1/workspaces/acme/containers/" + container.String() + "/processes"
	for _, c := range []struct {
		state  string
		status int
		code   apitypes.ErrorCode
	}{
		{"pending", http.StatusServiceUnavailable, apitypes.Unavailable},
		{"stopped", http.StatusConflict, apitypes.Conflict},
	} {
		if _, err := e.pool.Exec(t.Context(), "update containers set state = $2 where id = $1", container, c.state); err != nil {
			t.Fatal(err)
		}
		var apiErr apitypes.Error
		if status := e.do("GET", processes, e.owner, nil, &apiErr); status != c.status || apiErr.Code != c.code {
			t.Errorf("a process call on a %s container: %d %+v, want %d %s", c.state, status, apiErr, c.status, c.code)
		}
	}

	shell, resp, err := websocket.Dial(t.Context(), e.url+"/v1/workspaces/acme/containers/"+container.String()+"/shell",
		&websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + e.owner}}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = shell.CloseNow() }()
	if resp.Body != nil {
		_ = resp.Body.Close()
	}
	for {
		if _, _, err = shell.Read(t.Context()); err != nil {
			break
		}
	}
	if status := websocket.CloseStatus(err); status != websocket.StatusPolicyViolation {
		t.Errorf("a shell on a stopped container closed with %d (%v), want %d: nothing to try again", status, err, websocket.StatusPolicyViolation)
	}
}
