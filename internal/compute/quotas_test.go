package compute_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/AmbientWare/lazycloud/internal/compute/ec2fake"

	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

func TestQuotaReadsAreStoredAndARefusalCoolsTheClass(t *testing.T) {
	t.Parallel()
	o, emulator, ec2 := reserveFleet(t)
	quotas := map[string]float64{
		"L-1216C47A": 64, "L-34B43A08": 32, "L-DB2E81BA": 8, "L-3819A6DF": 16, "L-417A185B": 0, "L-7212CCBC": 0,
	}
	emulator.On("GetServiceQuota", func(call ec2fake.Call) ec2fake.Reply {
		if !strings.Contains(call.Header.Get("Authorization"), "/us-east-2/") {
			return ec2fake.Reply{Status: http.StatusBadRequest, Body: `{"__type":"AccessDeniedException","Message":"denied"}`}
		}
		var in struct{ ServiceCode, QuotaCode string }
		if err := json.Unmarshal(call.Body, &in); err != nil || in.ServiceCode != "ec2" {
			t.Errorf("GetServiceQuota %s, want an EC2 quota", call.Body)
		}
		return ec2fake.OK(fmt.Sprintf(`{"Quota":{"ServiceCode":"ec2","QuotaCode":%q,"Value":%g,"Unit":"None"}}`, in.QuotaCode, quotas[in.QuotaCode]))
	})
	stored, err := o.compute.RefreshQuotas(t.Context(), discard())
	if stored != 6 || err == nil || !strings.Contains(err.Error(), "us-west-1") {
		t.Fatalf("refresh stored %d (%v), want six us-east-2 quotas and the us-west-1 failure", stored, err)
	}
	reads := len(emulator.Calls("GetServiceQuota"))
	if _, err := o.compute.RefreshQuotas(t.Context(), discard()); err != nil || len(emulator.Calls("GetServiceQuota")) != reads {
		t.Fatalf("a second refresh read %d quotas (%v), want none before the recheck", len(emulator.Calls("GetServiceQuota"))-reads, err)
	}
	ec2.Refuse = func(call ec2fake.Call) (ec2fake.Reply, bool) {
		return ec2fake.Error(http.StatusBadRequest, "VcpuLimitExceeded", "You have requested more vCPU capacity than your current vCPU limit"),
			call.Action == "RunInstances"
	}
	dbtest.Exec(t, o.pool, `insert into hosts (name, state, kind, provider, phase, cpu_millis, memory_bytes, gpu_type, gpu_count, region, instance_type, market)
values ('g', 'offline', 'platform', 'aws', 'requested', 3500, 14::bigint << 30, 'T4', 1, 'us-east-2', 'g4dn.xlarge', 'spot')`)
	spotPrices(t, o)
	if n := launch(t, o); n != 0 {
		t.Fatalf("launched %d past the quota", n)
	}
	inRegion := 0
	for _, call := range emulator.Calls("RunInstances") {
		if strings.HasPrefix(call.Form.Get("SubnetId"), "subnet-east-") {
			inRegion++
		}
	}
	if inRegion != 1 {
		t.Fatalf("%d launches tried in us-east-2, want none after the refusal: it holds for every G Spot pool there", inRegion)
	}

	type quota struct {
		vcpus   *int32
		refused bool
	}
	got := map[string]quota{}
	rows, err := o.pool.Query(t.Context(),
		"select region || '/' || quota_class || '/' || market, vcpus, coalesce(refused_until > now(), false) from fleet_quotas")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var key string
		var q quota
		if err := rows.Scan(&key, &q.vcpus, &q.refused); err != nil {
			t.Fatal(err)
		}
		got[key] = q
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	vcpus := func(q quota) int32 {
		if q.vcpus == nil {
			return -1
		}
		return *q.vcpus
	}
	if q := got["us-east-2/standard/spot"]; vcpus(q) != 32 || q.refused {
		t.Errorf("standard spot quota %d (refused %t), want 32", vcpus(q), q.refused)
	}
	if q := got["us-east-2/standard/on_demand"]; vcpus(q) != 64 {
		t.Errorf("standard on-demand quota %d, want 64", vcpus(q))
	}
	if q := got["us-east-2/g/spot"]; !q.refused {
		t.Errorf("G spot quota %d not cooled by the refusal", vcpus(q))
	}
	if q := got["us-east-2/g/on_demand"]; vcpus(q) != 8 || q.refused {
		t.Errorf("G on-demand quota %d (refused %t), want 8 and not cooled", vcpus(q), q.refused)
	}
	if q := got["us-west-1/standard/spot"]; q.vcpus != nil {
		t.Errorf("us-west-1 quota %d stored after a failed read, want none", vcpus(q))
	}

	dbtest.Exec(t, o.pool, "update fleet_quotas set vcpus = 0 where region = 'us-east-2' and quota_class = 'standard' and market = 'spot'")
	dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
	container := pendingContainer(t, o.pool, dev, newRelease(t, o.pool, dev, `{}`), 1000, gib)
	planCapacity(t, o)
	if bought := dbtest.One[string](t, o.pool, "select h.market || ' ' || h.region from containers c join hosts h on h.id = c.capacity_host_id where c.id = $1", container); bought != "spot us-west-1" {
		t.Errorf("bought %s for CPU work, want Spot in us-west-1 while us-east-2 has no Spot quota", bought)
	}
}
