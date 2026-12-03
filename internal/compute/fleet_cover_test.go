package compute

import (
	"slices"
	"testing"

	"github.com/AmbientWare/lazycloud/internal/cpu"
)

func cpuGiB(millis cpu.Millis, memGiB int64) FleetCapacity {
	return FleetCapacity{CPUMillis: millis, MemoryBytes: memGiB * gib}
}

func coverOffer(name string, usable FleetCapacity, hourly int64) FleetOffer {
	return FleetOffer{Type: CatalogType{Name: name}, Region: "us-east-2", ZoneID: "use2-az1", Market: MarketOnDemand, Usable: usable, HourlyMicros: hourly, StoppedMicros: hourly / 10}
}

func hourlyCost(o FleetOffer) int64 { return o.HourlyMicros }

func TestCoverChoosesTheLowerTotalCostForRequiredCapacity(t *testing.T) {
	t.Parallel()
	little := coverOffer("small", cpuGiB(8000, 16), 100_000)
	medium := coverOffer("medium", cpuGiB(16_000, 32), 250_000)
	big := coverOffer("large", cpuGiB(32_000, 64), 300_000)
	fourDisks := coverOffer("four-disks", cpuGiB(32_000, 64), 300_000)
	fourDisks.Type.Topology = twoPerCore(8)
	if slots := fourDisks.Type.DiskSlots(); slots < 4 || slots >= 6 {
		t.Fatalf("the disk row needs a type that attaches two of its three containers, got %d slots", slots)
	}
	tooLarge := CoverItem{Shape: big.Usable, Count: 1}
	for _, c := range []struct {
		name   string
		offers []FleetOffer
		need   CoverNeed
		want   []string
		unmet  []CoverItem
	}{
		{"one small host of capacity", []FleetOffer{little, big}, CoverNeed{Aggregate: little.Usable}, []string{"small"}, nil},
		{"four small hosts of capacity cost less as one large", []FleetOffer{little, big}, CoverNeed{Aggregate: little.Usable.Times(4)}, []string{"large"}, nil},
		{
			"a container is never split across hosts", []FleetOffer{little, big},
			CoverNeed{Items: []CoverItem{{Shape: cpuGiB(16_000, 32), Count: 1}}}, []string{"large"}, nil,
		},
		{
			"the host that fits every container beats two that fit one each", []FleetOffer{little, medium},
			CoverNeed{Items: []CoverItem{{Shape: cpuGiB(5000, 10), Count: 3}}}, []string{"medium"}, nil,
		},
		{
			"a container no offer holds does not block the others", []FleetOffer{little},
			CoverNeed{Items: []CoverItem{{Shape: cpuGiB(5000, 10), Count: 2}, tooLarge}}, []string{"small", "small"}, []CoverItem{tooLarge},
		},
		{
			"a host takes no more disks than it has slots", []FleetOffer{fourDisks},
			CoverNeed{Items: []CoverItem{{Shape: cpuGiB(1000, 2), Disks: 2, Count: 3}}}, []string{"four-disks", "four-disks"}, nil,
		},
	} {
		r := Cover(c.offers, c.need, hourlyCost, CoverLimits{Nodes: 16})
		var bought []string
		for _, n := range r.Nodes {
			bought = append(bought, n.Offer.Type.Name)
		}
		if !slices.Equal(bought, c.want) || !slices.Equal(r.UnmetItems, c.unmet) || r.Complete(c.need) != (c.unmet == nil) {
			t.Errorf("%s: bought %v leaving %+v, want %v leaving %+v", c.name, bought, r.UnmetItems, c.want, c.unmet)
		}
	}
}
