package edge

import (
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

func TestRequestListingReadsOnlyTheAppsRequests(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	e := newTestEdge(t, pool)
	ws, wl, rel, _, _ := releaseFixture(t, pool)
	var other, otherRelease uuid.UUID
	if err := pool.QueryRow(t.Context(), `
with a as (insert into apps (workspace_id, name, state) values ($1, 'busy', 'active') returning id),
     w as (insert into workloads (app_id, kind, name, desired_state) select id, 'endpoint', 'api', 'active' from a returning id),
     r as (insert into releases (workload_id, version, spec, spec_digest, source_sha256)
           select id, 1, '{}'::jsonb, sha256('spec'), sha256('src') from w returning id)
select w.id, r.id from w, r`, ws).Scan(&other, &otherRelease); err != nil {
		t.Fatal(err)
	}
	insert := `insert into http_requests (id, workspace_id, workload_id, release_id, method, path, status, started_at, duration_ms, request_bytes, response_bytes, expires_at)
select uuidv7(), $1, $2, $3, 'GET', '/', 200, now(), 1, 0, 0, now() + interval '1 day' from generate_series(1, $4)`
	exec := func(workload, release uuid.UUID, n int) {
		if _, err := pool.Exec(t.Context(), insert, ws, workload, release, n); err != nil {
			t.Fatal(err)
		}
	}
	exec(wl, rel, 3)
	exec(other, otherRelease, 5)

	first, next, err := e.ListRequests(t.Context(), identity.WorkspaceID(ws), "shop", nil, nil, 2)
	if err != nil || len(first) != 2 || next == nil || first[0].Id.String() <= first[1].Id.String() {
		t.Fatalf("first page %+v next %v: %v; want the 2 newest of shop's 3", first, next, err)
	}
	rest, after, err := e.ListRequests(t.Context(), identity.WorkspaceID(ws), "shop", nil, next, 2)
	if err != nil || len(rest) != 1 || after != nil || rest[0].Id.String() >= first[1].Id.String() {
		t.Fatalf("second page %+v next %v: %v; want shop's oldest and no cursor", rest, after, err)
	}
}
