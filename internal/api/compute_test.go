package api_test

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

func (e *env) get(path string) (int, []byte) {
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
	return resp.StatusCode, body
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

	status, script := e.get("/install/agent")
	if status != 200 || !strings.Contains(string(script), `CONFIGURED_VERSION="1.0.0"`) ||
		!strings.Contains(string(script), `CONFIGURED_AMD64_SHA256="`+digest+`"`) {
		t.Fatalf("install script %d does not carry the target release:\n%.400s", status, script)
	}
	status, body := e.get("/install/agent/1.0.0/linux/amd64")
	if status != 200 || string(body) != string(data) {
		t.Fatalf("GET the 1.0.0 archive: %d, %d bytes", status, len(body))
	}
	for path, want := range map[string]int{
		"/install/agent/2.0.0/linux/amd64":    404,
		"/install/agent/1.0.0/linux/arm64":    404,
		"/install/agent/1.0.0/darwin/amd64":   404,
		"/install/agent/..%2Fetc/linux/amd64": 404,
	} {
		if status, _ := e.get(path); status != want {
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

func TestComputeStatusCountsTheInstancesTheListShows(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.deploy()
	read := func() (apitypes.ComputeSummary, map[apitypes.MachineLifecycle]int) {
		t.Helper()
		var status apitypes.ComputeSummary
		var page apitypes.ComputeInstancePage
		if code := e.do("GET", "/v1/workspaces/acme/compute", e.owner, nil, &status); code != 200 {
			t.Fatalf("compute status: %d", code)
		}
		if code := e.do("GET", "/v1/compute/instances", e.owner, nil, &page); code != 200 || page.NextCursor != nil {
			t.Fatalf("compute instances: %d %+v", code, page)
		}
		listed := map[apitypes.MachineLifecycle]int{}
		for _, i := range page.Instances {
			listed[i.Lifecycle]++
		}
		return status, listed
	}

	dbtest.Exec(t, e.pool, `
with host as (insert into hosts (name, token_hash, state, last_seen_at, cpu_millis, memory_bytes)
              values ('platform', sha256('platform'), 'online', now() + interval '1 hour', 4000, 1 << 32) returning id)
insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes)
select w.id, r.id, r.workload_id, 'ready', host.id, 1, 1000, 1 << 28 from workspaces w, releases r, host where w.name = 'acme'`)
	if status, listed := read(); status.Instances.Total != 0 || status.Instances.Ready != 0 || len(listed) != 0 {
		t.Fatalf("on platform compute the status counts %+v and the list shows %v, want neither to name the platform's hosts", status.Instances, listed)
	}

	e.connectAccount()
	for _, h := range []struct {
		phase, state string
		silent       time.Duration
		failure      *string
	}{
		{phase: "ready", state: "online"},
		{phase: "ready", state: "online", silent: compute.LivenessTimeout + time.Second},
		{phase: "provisioning", state: "offline"},
		{phase: "failed", state: "offline", failure: new("service_lost")},
		{phase: "failed", state: "offline", failure: new("no_capacity")},
		{phase: "deleted", state: "retired"},
	} {
		dbtest.Exec(t, e.pool, `
insert into hosts (name, state, last_seen_at, cpu_millis, memory_bytes, kind, provider, connection_id, phase, failure,
                   region, instance_type, market)
select 'lazycloud-m7i.xlarge', $1, now() - make_interval(secs => $2::float8), 4000, 16::bigint << 30, 'connection', 'aws', id, $3, $4,
       'us-east-2', 'm7i.xlarge', 'on_demand'
from cloud_connections`, h.state, h.silent.Seconds(), h.phase, h.failure)
	}
	status, listed := read()
	want := map[apitypes.MachineLifecycle]int{
		apitypes.MachineLifecycleReady: 1, apitypes.MachineLifecycleOffline: 1, apitypes.MachineLifecycleProvisioning: 1,
		apitypes.MachineLifecycleFailed: 1, apitypes.MachineLifecycleDeleted: 1,
	}
	if !maps.Equal(listed, want) {
		t.Fatalf("listed instances by lifecycle %v, want %v", listed, want)
	}
	counts := status.Instances
	if counts.Ready != listed[apitypes.MachineLifecycleReady] || counts.Pending != listed[apitypes.MachineLifecycleProvisioning] ||
		counts.Degraded != listed[apitypes.MachineLifecycleOffline]+listed[apitypes.MachineLifecycleFailed] ||
		counts.Total != len(want)-listed[apitypes.MachineLifecycleDeleted] {
		t.Fatalf("status counts %+v for the listed instances %v", counts, listed)
	}
}

func TestComputeStatusEstimatesAStoppedReserveAtLessThanItsRunningPrice(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.deploy()
	e.connectAccount()
	const running = 1_000_000
	for _, phase := range []string{"ready", "stopped"} {
		dbtest.Exec(t, e.pool, `
insert into hosts (name, state, last_seen_at, cpu_millis, memory_bytes, kind, provider, connection_id, phase,
                   region, instance_type, market, hourly_micros)
select 'lazycloud-m7i.xlarge', 'online', now(), 4000, 16::bigint << 30, 'connection', 'aws', id, $1,
       'us-east-2', 'm7i.xlarge', 'on_demand', $2
from cloud_connections`, phase, running)
	}
	var status apitypes.ComputeSummary
	if code := e.do("GET", "/v1/workspaces/acme/compute", e.owner, nil, &status); code != 200 || status.Cost.HourlyMicros == nil {
		t.Fatalf("compute status: %d %+v", code, status.Cost)
	}
	if hourly := *status.Cost.HourlyMicros; hourly <= running || hourly >= 2*running {
		t.Fatalf("a running host and a stopped reserve at %d an hour running are estimated at %d; want the running price and the reserve's disk", running, hourly)
	}
}

func TestAMachineThatStoppedReportingIsListedOffline(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	for name, h := range map[string]struct {
		state  string
		silent time.Duration
	}{
		"serving": {"online", 0},
		"stopped": {"offline", 5 * time.Second},
		"silent":  {"online", compute.LivenessTimeout + time.Second},
		"lost":    {"lost", compute.LivenessTimeout + time.Second},
	} {
		dbtest.Exec(t, e.pool, `
insert into hosts (name, token_hash, state, last_seen_at, cpu_millis, memory_bytes, kind, account_id, phase, phase_message)
values ($1::text, sha256($1::text::bytea), $2, now() - make_interval(secs => $3::float8), 4000, 8::bigint << 30, 'machine',
        (select id from users where email = 'owner@example.com'), 'ready', $4)`, name, h.state, h.silent.Seconds(), compute.PhaseReady.Message())
	}
	var page apitypes.MachinePage
	if status := e.do("GET", "/v1/machines", e.owner, nil, &page); status != 200 || len(page.Machines) != 4 {
		t.Fatalf("list machines: %d %+v", status, page)
	}
	for _, m := range page.Machines {
		serving := m.Name == "serving"
		want := apitypes.MachineLifecycleOffline
		if serving {
			want = apitypes.MachineLifecycleReady
		}
		if m.Lifecycle != want || m.Connected != serving || m.Schedulable != serving ||
			(m.LifecycleMessage == compute.PhaseReady.Message()) != serving {
			t.Errorf("machine %s is listed %s (%q), connected %v, schedulable %v; want %s", m.Name, m.Lifecycle, m.LifecycleMessage, m.Connected, m.Schedulable, want)
		}
	}
}

func TestAMachineInEveryPhaseIsListedInALifecycleTheContractNames(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	check := dbtest.One[string](t, e.pool, `select pg_get_constraintdef(oid) from pg_constraint where conname = 'hosts_phase_check'`)
	phases := regexp.MustCompile(`'(\w+)'`).FindAllStringSubmatch(check, -1)
	for _, phase := range phases {
		dbtest.Exec(t, e.pool, `
insert into hosts (name, token_hash, state, last_seen_at, cpu_millis, memory_bytes, kind, account_id, phase)
values ($1::text, sha256($1::text::bytea), 'online', now() + interval '1 hour', 4000, 8::bigint << 30, 'machine',
        (select id from users where email = 'owner@example.com'), $1)`, phase[1])
	}
	var page apitypes.MachinePage
	if status := e.do("GET", "/v1/machines", e.owner, nil, &page); status != 200 || len(page.Machines) != len(phases)-1 {
		t.Fatalf("list machines in %d phases, the deleted one unlisted: %d %+v", len(phases), status, page)
	}
	for _, m := range page.Machines {
		if !m.Lifecycle.Valid() {
			t.Errorf("a machine in phase %s is listed as %q, which the contract does not name", m.Name, m.Lifecycle)
		}
	}
}

func TestAMachineThatJoinedAsArm64IsListedSoAndRefusesAnAmd64Image(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e := newEnv(t)
	digests := map[string]string{"amd64": strings.Repeat("a", 64), "arm64": strings.Repeat("b", 64)}
	if err := e.compute.PublishAgentRelease(ctx, compute.AgentRelease{Version: "1.0.0", SHA256: digests}); err != nil {
		t.Fatal(err)
	}
	var join apitypes.MachineJoinCommand
	if status := e.do("POST", "/v1/machines/join-command", e.owner, map[string]any{"name": "pi", "workspaces": []string{"acme"}}, &join); status != 201 {
		t.Fatalf("join command: %d", status)
	}
	for architecture, digest := range digests {
		if flag := "--agent-" + architecture + "-sha256 " + digest; !strings.Contains(join.Command, flag) {
			t.Errorf("the join command lacks %s:\n%s", flag, join.Command)
		}
	}
	listed := func() *apitypes.ImageArchitecture {
		t.Helper()
		var page apitypes.MachinePage
		if status := e.do("GET", "/v1/machines", e.owner, nil, &page); status != 200 || len(page.Machines) != 1 {
			t.Fatalf("list machines: %d %+v", status, page)
		}
		return page.Machines[0].Architecture
	}
	if got := listed(); got != nil {
		t.Fatalf("a machine that has not joined is listed as %s, want no architecture", *got)
	}
	token := regexp.MustCompile(`--join-token (\S+)`).FindStringSubmatch(join.Command)
	if token == nil {
		t.Fatalf("the join command carries no token:\n%s", join.Command)
	}
	report := compute.HostReport{Hostname: "pi", Capacity: compute.Capacity{CPUMillis: 4000, MemoryBytes: 8 << 30}, Architecture: "arm64"}
	if _, _, err := e.compute.Enroll(ctx, token[1], report); err != nil {
		t.Fatal(err)
	}
	if got := listed(); got == nil || *got != apitypes.ImageArchitectureArm64 {
		t.Fatalf("a machine that joined as arm64 is listed as %v", got)
	}

	source := dbtest.One[string](t, e.pool, `
with ws as (select id from workspaces where name = 'acme'),
     src as (insert into source_objects (workspace_id, sha256, size_bytes) select id, sha256('src'), 1 from ws),
     img as (insert into images (digest, id, dockerfile, python_version, architecture, reference, ready_at)
             values (sha256('image'), 'img_000000000000000000000001', 'FROM x', '3.12', 'amd64', 'registry.example.com/i@sha256:' || repeat('1', 64), now())
             returning digest),
     mine as (insert into workspace_images (workspace_id, image_digest) select ws.id, img.digest from ws, img)
select encode(sha256('src'), 'hex')`)
	spec := apitypes.WorkloadSpec{
		Kind: apitypes.WorkloadKindFunction, Name: "summarize_sales", Runtime: new(apitypes.Python), Handler: new("reports:summarize_sales"), Source: apitypes.SourceRef{Sha256: source},
		Image:     apitypes.ImageSpec{PythonVersion: new(apitypes.N312), ImageId: new("img_000000000000000000000001")},
		Resources: apitypes.Resources{CpuMillis: 1000, MemoryMib: 512},
		Placement: &apitypes.Placement{Machine: new("pi")},
	}
	var apiErr apitypes.Error
	status := e.do("POST", "/v1/workspaces/acme/apps/reports/deployments", e.owner, apitypes.DeploymentRequest{Workloads: []apitypes.WorkloadSpec{spec}}, &apiErr)
	if status != 400 || !strings.Contains(apiErr.Message, "arm64") || !strings.Contains(apiErr.Message, "amd64") {
		t.Fatalf("deploy of an amd64 image pinned to an arm64 machine: %d %q, want 400 naming both architectures", status, apiErr.Message)
	}
}

func TestARunPinnedToAnOfflineMachineFailsAtOnceEvenWhenItsWorkingTreeIsDeployed(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dbtest.Exec(t, e.pool, `
with machine as (
    insert into hosts (name, token_hash, state, last_seen_at, cpu_millis, memory_bytes, kind, account_id, phase)
    values ('pi', sha256('pi'), 'online', now() + interval '1 hour', 4000, 8::bigint << 30, 'machine', (select id from users where email = 'owner@example.com'), 'ready')
    returning id)
insert into host_workspaces (host_id, workspace_id) select machine.id, w.id from machine, workspaces w where w.name = 'acme'`)
	source := dbtest.One[string](t, e.pool, `
insert into source_objects (workspace_id, sha256, size_bytes) select id, sha256('src'), 1 from workspaces where name = 'acme'
returning encode(sha256, 'hex')`)
	spec := apitypes.WorkloadSpec{
		Kind: apitypes.WorkloadKindFunction, Name: "summarize_sales", Runtime: new(apitypes.Python), Handler: new("reports:summarize_sales"), Source: apitypes.SourceRef{Sha256: source},
		Image:     apitypes.ImageSpec{PythonVersion: new(apitypes.N312)},
		Resources: apitypes.Resources{CpuMillis: 1000, MemoryMib: 512},
		Placement: &apitypes.Placement{Machine: new("pi")},
	}
	const deployments, releases = "/v1/workspaces/acme/apps/reports/deployments", "/v1/workspaces/acme/apps/reports/releases"
	if status := e.do("POST", deployments, e.owner, apitypes.DeploymentRequest{Workloads: []apitypes.WorkloadSpec{spec}}, nil); status != 200 {
		t.Fatalf("deploy pinned to a ready machine: %d", status)
	}
	var deployed apitypes.Release
	if status := e.do("POST", releases, e.owner, spec, &deployed); status != 200 || deployed.Version == nil {
		t.Fatalf("run of the deployed working tree on a ready machine: %d %+v, want the deployed release", status, deployed)
	}

	dbtest.Exec(t, e.pool, "update hosts set last_seen_at = now() - make_interval(secs => $1) where name = 'pi'", (2 * compute.LivenessTimeout).Seconds())
	var refused apitypes.Error
	if status := e.do("POST", releases, e.owner, spec, &refused); status != 409 || !strings.Contains(refused.Message, "offline") {
		t.Fatalf("run of the deployed working tree on an offline machine: %d %q, want 409 saying it is offline", status, refused.Message)
	}
	if status := e.do("POST", deployments, e.owner, apitypes.DeploymentRequest{Workloads: []apitypes.WorkloadSpec{spec}}, nil); status != 200 {
		t.Fatalf("deploy pinned to an offline machine: %d, want it accepted to wait", status)
	}
}
