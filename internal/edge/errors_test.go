package edge

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

// Callers of an app's host parse the platform's own refusals as the API's:
// every error the edge answers there is the contract's Error.
func TestAnErrorTheEdgeAnswersOnAnAppHostIsTheContractsError(t *testing.T) {
	t.Parallel()
	document, err := openapi3.NewLoader().LoadFromFile("../../contracts/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	contractError := document.Components.Schemas["Error"].Value
	pool := dbtest.New(t)
	host := dbtest.NewHost(t, pool, 4000, 1<<32)
	pod, _ := podFixture(t, pool, host, "pods", 4)
	release := dbtest.One[uuid.UUID](t, pool, "select active_release_id from workloads where id = $1", pod)
	function := dbtest.One[uuid.UUID](t, pool, `
with w as (insert into workloads (app_id, kind, name, desired_state)
           select app_id, 'function', 'summarize', 'active' from workloads where id = $1 returning id),
     route as (insert into http_routes (workload_id, subdomain) select id, 'summarize-0123abcd' from w),
     r as (insert into releases (workload_id, version, spec, spec_digest, source_sha256)
           select id, 1, '{"authorized": false}'::jsonb, sha256('summarize'), sha256('src') from w)
select id from w`, pod)
	dbtest.Exec(t, pool, "update workloads set active_release_id = (select id from releases where workload_id = $1) where id = $1", function)
	e := newTestEdge(t, pool)
	for _, c := range []struct {
		kind, method, host string
		status             int
	}{
		{"a workload", http.MethodGet, "nothing-0123abcd", http.StatusNotFound},
		{"a pod's port", http.MethodGet, release.String() + "-" + strconv.Itoa(podFixturePort+1), http.StatusNotFound},
		{"a function invoke", http.MethodGet, "summarize-0123abcd", http.StatusMethodNotAllowed},
	} {
		w := httptest.NewRecorder()
		e.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), c.method, "http://"+c.host+".lazycloud.localhost:8082/", nil))
		var answer any
		if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil || w.Code != c.status {
			t.Errorf("%s answered %d %s; want %d", c.kind, w.Code, w.Body, c.status)
			continue
		}
		if err := contractError.VisitJSON(answer); err != nil {
			t.Errorf("%s answered %s, which is not the contract's Error: %v", c.kind, w.Body, err)
		}
	}
}
