package control

import (
	"maps"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

func TestSubdomainLabelsAreStable(t *testing.T) {
	t.Parallel()
	ws := uuid.MustParse("0199a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b")
	cases := []struct {
		app, name string
		kind      apitypes.WorkloadKind
		want      string
	}{
		{"api_demo", "count_words", apitypes.WorkloadKindEndpoint, "count-words-ab830fac"},
		{"web_app", "service", apitypes.WorkloadKindWeb, "service-f02bfa34"},
		{"reports", "summarize", apitypes.WorkloadKindFunction, "summarize-b75627f9"},
		{"x", "__", apitypes.WorkloadKindFunction, "fde6fa56"},
		{"x", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAA_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", apitypes.WorkloadKindEndpoint, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-bbbbbbbbbbbbbbbb-cbd797ef"},
	}
	for _, c := range cases {
		if got := Subdomain(ws, c.app, c.name, c.kind); got != c.want {
			t.Errorf("Subdomain(%s, %s, %s) = %s; want %s", c.app, c.name, c.kind, got, c.want)
		}
	}
}

func endpoint(name string, http apitypes.HttpSpec) apitypes.WorkloadSpec {
	spec := function(name)
	spec.Kind, spec.Http = apitypes.WorkloadKindWeb, &http
	if http.Kind == apitypes.HttpKindEndpoint {
		spec.Kind = apitypes.WorkloadKindEndpoint
	}
	return spec
}

func TestDeployEndpointResolvesHTTPDefaultsAndClaimsItsSubdomain(t *testing.T) {
	t.Parallel()
	pool, ws := fixture(t)
	c := NewControl(pool)

	d := deploy(t, c, ws, false, endpoint("count", apitypes.HttpSpec{Kind: apitypes.HttpKindEndpoint}), function("count"))
	spec := d.Releases[0].Spec
	h := spec.Http
	if *h.Route != "/" || len(*h.Methods) != 2 || !*spec.Authorized {
		t.Fatalf("endpoint defaults not resolved: %+v http %+v", spec, h)
	}

	routes := dbtest.One[map[string]string](t, pool, "select jsonb_object_agg(w.kind, r.subdomain) from workloads w join http_routes r on r.workload_id = w.id")
	claimed := Subdomain(uuid.UUID(ws), "reports", "count", apitypes.WorkloadKindFunction)
	if want := map[string]string{
		"endpoint": Subdomain(uuid.UUID(ws), "reports", "count", apitypes.WorkloadKindEndpoint), "function": claimed,
	}; !maps.Equal(routes, want) {
		t.Fatalf("routes %v; want %v", routes, want)
	}

	pruned := deploy(t, c, ws, true, endpoint("count", apitypes.HttpSpec{Kind: apitypes.HttpKindEndpoint}))
	if len(pruned.Pruned) != 1 || pruned.Pruned[0] != "count" {
		t.Fatalf("pruned %v; want the function count", pruned.Pruned)
	}
	if deleted := dbtest.One[string](t, pool, `select kind from workloads where desired_state = 'deleted'`); deleted != "function" {
		t.Fatalf("deleted workload kind %q; want function", deleted)
	}

	deploy(t, c, ws, false, function("count"))
	if again := dbtest.One[string](t, pool, `select r.subdomain from http_routes r join workloads w on w.id = r.workload_id
		where w.kind = 'function' and w.desired_state = 'active'`); again != claimed {
		t.Fatalf("redeployed function subdomain %q; want %s", again, claimed)
	}
}

func TestDeployCustomDomainNeedsAnOwnerRegistrationAndOneDeployment(t *testing.T) {
	t.Parallel()
	pool, ws := fixture(t)
	c := NewControl(pool)
	domain := "api.acme.com"
	spec := endpoint("count", apitypes.HttpSpec{Kind: apitypes.HttpKindEndpoint, Domain: &domain})

	_, err := c.Deploy(t.Context(), ws, "reports", apitypes.DeploymentRequest{Workloads: []apitypes.WorkloadSpec{spec}})
	if apitypes.CodeOf(err) != apitypes.InvalidRequest {
		t.Fatalf("deploy with an unregistered domain: %v; want a InvalidSpec refusal", err)
	}

	dbtest.Exec(t, pool, `
insert into custom_domains (user_id, hostname, phase)
select user_id, $2, 'awaiting_verification' from workspace_members where workspace_id = $1 and role = 'owner'`, uuid.UUID(ws), domain)
	dbtest.Exec(t, pool, `update billing_accounts set complimentary_since = null`)
	_, err = c.Deploy(t.Context(), ws, "reports", apitypes.DeploymentRequest{Workloads: []apitypes.WorkloadSpec{spec}})
	if apitypes.CodeOf(err) != apitypes.PaymentRequired {
		t.Fatalf("deploy a custom domain on the Free plan: %v; want a PaymentRequired refusal", err)
	}
	dbtest.Exec(t, pool, `
update billing_accounts set terms_version = $2
where user_id = (select user_id from workspace_members where workspace_id = $1 and role = 'owner')`, uuid.UUID(ws), string(billing.TermsTeam))
	deploy(t, c, ws, false, spec)

	_, err = c.Deploy(t.Context(), ws, "other", apitypes.DeploymentRequest{Workloads: []apitypes.WorkloadSpec{spec}})
	if apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("second deployment of %s: %v; want a RouteConflict refusal", domain, err)
	}
}

func TestAnHTTPWorkloadsTimeoutStaysUnderWhatItsAddressAllows(t *testing.T) {
	t.Parallel()
	longest := int(RequestTimeout / time.Second)
	slow := endpoint("slow", apitypes.HttpSpec{Kind: apitypes.HttpKindEndpoint})
	for seconds, refused := range map[int]bool{longest: false, longest + 1: true} {
		slow.TimeoutSeconds = &seconds
		if _, err := Resolve(slow); (apitypes.CodeOf(err) == apitypes.InvalidRequest) != refused || (err != nil) != refused {
			t.Errorf("an endpoint with a timeout of %d seconds: %v; want refused %v", seconds, err, refused)
		}
	}
}
