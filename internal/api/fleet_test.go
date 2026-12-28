package api_test

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

type fleetHost struct {
	instance, phase, evidence string
	reserve, prepared         *string
	agent                     string
	online                    bool
}

func (e *env) fleetHost(h fleetHost) uuid.UUID {
	e.t.Helper()
	state, seen := "offline", (*time.Time)(nil)
	if h.online {
		now := time.Now()
		state, seen = "online", &now
	}
	evidence := h.evidence
	if evidence == "" {
		evidence = "unknown"
	}
	var id uuid.UUID
	if err := e.pool.QueryRow(e.t.Context(), `
insert into hosts (name, token_hash, state, last_seen_at, cpu_millis, memory_bytes, provider, kind, phase, region,
                   instance_type, market, instance_id, reserve_mode, image_evidence, prepared_agent_version, agent_version)
values ('lazycloud-m7i.xlarge', sha256(random()::text::bytea), $1, $2, 4000, 16::bigint << 30, 'aws', 'platform', $3, 'us-east-2',
        'm7i.xlarge', 'on_demand', nullif($4, ''), $5, $6, $7, $8)
returning id`, state, seen, h.phase, h.instance, h.reserve, evidence, h.prepared, h.agent).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	return id
}

func (e *env) fleet(token string) apitypes.FleetSummary {
	e.t.Helper()
	var out apitypes.FleetSummary
	if status := e.do("GET", "/v1/fleet", token, nil, &out); status != 200 {
		e.t.Fatalf("fleet summary: %d", status)
	}
	return out
}

func TestFleetShowsLiveHostsInTheirStatesAndThePlanUntilItExpires(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e := newEnv(t)
	admin := e.token("admin@example.com", true)
	if err := e.compute.PublishAgentRelease(ctx, compute.AgentRelease{
		Version: "2.0.0", SHA256: map[string]string{"amd64": strings.Repeat("a", 64)}, RolloutPercent: 100,
	}); err != nil {
		t.Fatal(err)
	}
	type want struct {
		state apitypes.FleetState
		ready bool
	}
	hibernate, stop := new("hibernate"), new("stop")
	current, old := new("2.0.0"), new("1.0.0")
	wants := map[uuid.UUID]want{
		e.fleetHost(fleetHost{instance: "i-0serving", phase: "ready", online: true, agent: "2.0.0"}):           {apitypes.FleetServing, true},
		e.fleetHost(fleetHost{instance: "i-0outdated", phase: "ready", online: true, agent: "1.0.0"}):          {apitypes.FleetServing, false},
		e.fleetHost(fleetHost{instance: "i-0preparing", phase: "preparing", reserve: hibernate, online: true}): {apitypes.FleetPreparing, false},
		e.fleetHost(fleetHost{instance: "i-0stopping", phase: "stopping", reserve: hibernate}):                 {apitypes.FleetStopping, false},
		e.fleetHost(fleetHost{instance: "i-0stopped", phase: "stopped", reserve: stop, prepared: current}):     {apitypes.FleetStopped, true},
		e.fleetHost(fleetHost{instance: "i-0unverified", phase: "stopped", reserve: hibernate, prepared: current}): {
			apitypes.FleetHibernateUnverified, true,
		},
		e.fleetHost(fleetHost{instance: "i-0saved", phase: "stopped", reserve: hibernate, evidence: "saved", prepared: old}): {
			apitypes.FleetImageSaved, false,
		},
		e.fleetHost(fleetHost{instance: "i-0nosave", phase: "stopped", reserve: hibernate, evidence: "failed", prepared: current}): {
			apitypes.FleetStopped, true,
		},
		e.fleetHost(fleetHost{instance: "i-0resuming", phase: "resuming"}):                  {apitypes.FleetStarting, false},
		e.fleetHost(fleetHost{instance: "i-0refreshing", phase: "resuming", reserve: stop}): {apitypes.FleetPreparing, false},
		e.fleetHost(fleetHost{instance: "i-0terminating", phase: "terminating"}):            {apitypes.FleetTerminating, false},
	}
	failed := e.fleetHost(fleetHost{instance: "i-0failed", phase: "failed"})
	refused := e.fleetHost(fleetHost{phase: "failed"})
	requested := e.fleetHost(fleetHost{phase: "requested"})
	var machine uuid.UUID
	if err := e.pool.QueryRow(ctx, `
insert into hosts (name, token_hash, state, last_seen_at, cpu_millis, memory_bytes, kind, account_id)
values ('gpu-1', sha256(random()::text::bytea), 'online', now() + interval '1 hour', 4000, 8 << 30, 'machine', (select id from users where email = 'owner@example.com'))
returning id`).Scan(&machine); err != nil {
		t.Fatal(err)
	}
	got := map[uuid.UUID]apitypes.FleetNode{}
	var page apitypes.FleetNodePage
	if status := e.do("GET", "/v1/fleet/nodes?limit=100", admin, nil, &page); status != 200 || page.NextCursor != nil {
		t.Fatalf("fleet nodes: %d %+v", status, page)
	}
	for _, n := range page.Nodes {
		got[n.Id] = n
	}
	for _, absent := range []uuid.UUID{failed, refused, requested, machine} {
		if n, ok := got[absent]; ok {
			t.Errorf("a failed host, one without an instance or a customer's machine listed: %+v", n)
		}
	}
	if r := e.fleet(admin).Release; r == nil || r.Complete || r.Phases["current"] != 1 || r.Phases["updating"] != 1 || r.Phases["reserve"] != 6 {
		t.Errorf("rollout %+v, want one host current, one updating and six reserves", r)
	}
	for id, w := range wants {
		n, ok := got[id]
		switch {
		case !ok:
			t.Errorf("host %s missing", id)
		case n.State != w.state || n.Ready != w.ready || n.InstanceId == nil || *n.InstanceId == "":
			t.Errorf("node %v: state %s ready %v, want %s ready %v", pick.Value(n.InstanceId), n.State, n.Ready, w.state, w.ready)
		}
	}

	if plan := e.fleet(admin).Plan; plan != nil {
		t.Fatalf("fleet summary before any plan: %+v, want no plan", plan)
	}
	if _, err := e.compute.Plan(ctx, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("plan the fleet: %v", err)
	}
	published, err := e.compute.PublishedPlan(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if plan := e.fleet(admin).Plan; plan == nil || len(published) == 0 || len(plan.Markets) != len(published) ||
		!plan.GeneratedAt.Equal(published[0].GeneratedAt) || !plan.ExpiresAt.Equal(published[0].ExpiresAt) {
		t.Fatalf("fleet plan %+v, want the %d published markets", plan, len(published))
	}
	if _, err := e.pool.Exec(ctx, `update fleet_markets set generated_at = now() - interval '6 minutes', expires_at = now() - interval '1 minute'`); err != nil {
		t.Fatal(err)
	}
	if plan := e.fleet(admin).Plan; plan != nil {
		t.Fatalf("fleet summary with an expired plan: %+v, want no plan", plan)
	}
}

func TestOnlyAnAdministratorStopsAndResumesThePlatform(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	admin := e.token("admin@example.com", true)
	settings := apitypes.FleetGuardSettings{Enabled: true, LimitMicros: new(int64(150_000_000)), StartMinuteUtc: 210, EndMinuteUtc: 720}
	for _, r := range []struct {
		method, path string
		body         any
		stopped      bool
	}{
		{"PUT", "/v1/fleet/guard", settings, false},
		{"PUT", "/v1/fleet/stop", nil, true},
		{"GET", "/v1/fleet/guard", nil, true},
		{"DELETE", "/v1/fleet/stop", nil, false},
	} {
		if status := e.do(r.method, r.path, e.owner, r.body, nil); status != 403 {
			t.Errorf("a customer's %s %s: %d, want 403", r.method, r.path, status)
		}
		var got apitypes.FleetGuard
		if status := e.do(r.method, r.path, admin, r.body, &got); status != 200 || (got.StoppedAt != nil) != r.stopped ||
			got.Settings.StartMinuteUtc != 210 || got.Settings.LimitMicros == nil || *got.Settings.LimitMicros != 150_000_000 {
			t.Errorf("%s %s: %d %+v, want the saved limit and stopped %v", r.method, r.path, status, got, r.stopped)
		}
	}
	for name, change := range map[string]func(*apitypes.FleetGuardSettings){
		"no limit":              func(s *apitypes.FleetGuardSettings) { s.LimitMicros = nil },
		"a minute past the day": func(s *apitypes.FleetGuardSettings) { s.EndMinuteUtc = 1440 },
	} {
		bad := settings
		change(&bad)
		if status := e.do("PUT", "/v1/fleet/guard", admin, bad, nil); status != 400 {
			t.Errorf("a limit with %s: %d, want 400", name, status)
		}
	}
}
