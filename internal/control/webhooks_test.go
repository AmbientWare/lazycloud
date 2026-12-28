package control

import (
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/execution"
)

func TestActivatingAVersionAnnouncesWorkloadDeployed(t *testing.T) {
	t.Parallel()
	pool, ws := fixture(t)
	c := NewControl(pool)
	dbtest.Exec(t, pool, `insert into webhooks (workspace_id, url, events)
values ($1, 'https://example.com/hook', array['workload.deployed'])`, uuid.UUID(ws))
	deploy(t, c, ws, false, function("summarize"))
	deploy(t, c, ws, false, function("summarize"))
	deploy(t, c, ws, false, withConcurrency(function("summarize"), 2))
	id, err := c.FindWorkload(t.Context(), ws, WorkloadRef{App: "reports", Kind: apitypes.WorkloadKindFunction, Name: "summarize"})
	if err != nil {
		t.Fatal(err)
	}
	one := 1
	if _, err := c.StartWorkload(t.Context(), execution.CallerUser, ws, id, &one); err != nil {
		t.Fatal(err)
	}

	got := dbtest.One[[]string](t, pool, `
select array_agg(concat_ws(' ', data ->> 'app', data -> 'workload' ->> 'version', data ->> 'previous_version') order by id)
from webhook_deliveries where event = 'workload.deployed'`)
	if want := []string{"reports 1", "reports 2 1", "reports 1 2"}; !slices.Equal(got, want) {
		t.Fatalf("announced app, version and previous version %v, want %v", got, want)
	}
}
