package compute

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

func TestFleetAdminReadsStayFlatAsEndedHostsGrow(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	insert := func(n int, phase string) {
		dbtest.Exec(t, pool, `
insert into hosts (name, state, cpu_millis, memory_bytes, provider, kind, phase, instance_id)
select 'lazycloud-m7i.xlarge', 'offline', 4000, 16::bigint << 30, 'aws', 'platform', $1, 'i-' || gen_random_uuid()
from generate_series(1, $2)`, phase, n)
	}
	insert(20, "ready")
	measure := func() map[string]int {
		dbtest.Exec(t, pool, "analyze hosts")
		out := map[string]int{}
		for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
			out["rollout"] = max(out["rollout"], planBuffers(dbtest.Explain(t, pool, mode, fleetRollout, time.Now())))
			out["nodes"] = max(out["nodes"], planBuffers(dbtest.Explain(t, pool, mode, platformHosts, uuid.Nil, 51)))
		}
		return out
	}
	insert(500, "deleted")
	insert(500, "failed")
	small := measure()
	insert(9500, "deleted")
	insert(9500, "failed")
	large := measure()
	for name, before := range small {
		t.Logf("%s: %d buffers with 1,000 ended hosts, %d with 20,000", name, before, large[name])
		if large[name] > before+10 {
			t.Errorf("%s reads %d buffers with 20,000 ended hosts, %d with 1,000", name, large[name], before)
		}
	}
}
