package compute_test

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/compute/ec2fake"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

func spotPriceReply(prices ...[4]string) ec2fake.Reply {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<DescribeSpotPriceHistoryResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>req-0000</requestId><spotPriceHistorySet>`)
	for _, p := range prices {
		fmt.Fprintf(&b, `<item><instanceType>%s</instanceType><productDescription>Linux/UNIX</productDescription>`+
			`<spotPrice>%s</spotPrice><timestamp>%s</timestamp><availabilityZoneId>%s</availabilityZoneId></item>`,
			ec2fake.Esc(p[0]), ec2fake.Esc(p[1]), ec2fake.Esc(p[2]), ec2fake.Esc(p[3]))
	}
	b.WriteString(`</spotPriceHistorySet><nextToken/></DescribeSpotPriceHistoryResponse>`)
	return ec2fake.OK(b.String())
}

// placementScoreReply answers a placement score read with scores by zone
// id, each in the region its id names. Recorded from GetSpotPlacementScores
// in account 534742592531 on 2026-10-19 (g5.2xlarge, the four US regions,
// one instance in a single zone): ten zones, best first, and no NextToken,
// also with MaxResults 100.
func placementScoreReply(scores map[string]int) ec2fake.Reply {
	regions := map[string]string{"use1": "us-east-1", "use2": "us-east-2", "usw1": "us-west-1", "usw2": "us-west-2"}
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<GetSpotPlacementScoresResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>req-0000</requestId><spotPlacementScoreSet>`)
	for _, zone := range slices.Sorted(maps.Keys(scores)) {
		prefix, _, _ := strings.Cut(zone, "-")
		fmt.Fprintf(&b, `<item><region>%s</region><availabilityZoneId>%s</availabilityZoneId><score>%d</score></item>`,
			ec2fake.Esc(regions[prefix]), ec2fake.Esc(zone), scores[zone])
	}
	b.WriteString(`</spotPlacementScoreSet></GetSpotPlacementScoresResponse>`)
	return ec2fake.OK(b.String())
}

func TestPlacementScoresRankAScarcePoolBelowASlightlyDearerOne(t *testing.T) {
	t.Parallel()
	// AWS answers with at most ten zones, the best scored.
	full := map[string]int{"use2-az2": 2, "use2-az3": 1}
	for _, zone := range []string{"usw1-az1", "usw1-az3", "use2-az4", "use2-az5", "use2-az6", "use2-az7", "use2-az8", "use2-az9"} {
		full[zone] = 1
	}
	for _, c := range []struct {
		name, dearPrice string
		scores          map[string]int
		want            string
	}{
		{"scored 5, 1% dearer", "0.101000", map[string]int{"use2-az1": 5, "use2-az2": 9}, "use2-az2"},
		{"scored 5, three times dearer", "0.300000", map[string]int{"use2-az1": 5, "use2-az2": 9}, "use2-az1"},
		{"scored 1", "0.150000", map[string]int{"use2-az1": 1, "use2-az2": 2}, "use2-az2"},
		{"left out", "0.150000", full, "use2-az2"},
	} {
		o, emulator, _ := launchFleet(t, compute.Fleet{})
		prices := map[string]string{"use2-az1": "0.100000", "use2-az2": c.dearPrice}
		emulator.On("DescribeSpotPriceHistory", func(call ec2fake.Call) ec2fake.Reply {
			zone := call.Form.Get("AvailabilityZoneId")
			if price, ok := prices[zone]; ok {
				return spotPriceReply([4]string{"c6a.2xlarge", price, "2026-10-07T12:00:00Z", zone})
			}
			return spotPriceReply()
		})
		emulator.On("GetSpotPlacementScores", func(call ec2fake.Call) ec2fake.Reply {
			types := ec2fake.List(call.Form, "InstanceType")
			gpu := len(types) == 1 && (types[0][0] == 'g' || types[0][0] == 'p')
			if call.Form.Get("SingleAvailabilityZone") != "true" || call.Form.Get("TargetCapacity") != "1" ||
				!slices.Equal(ec2fake.List(call.Form, "RegionName"), []string{"us-east-2", "us-west-1"}) || (len(types) < 3 && !gpu) {
				t.Errorf("GetSpotPlacementScores %v, want one instance of a GPU type or a shape of three types or more in every fleet region", call.Form)
			}
			if slices.Contains(types, "c6a.2xlarge") {
				return placementScoreReply(c.scores)
			}
			return placementScoreReply(nil)
		})
		if _, err := o.compute.RefreshSpotPrices(t.Context(), discard()); err != nil {
			t.Fatal(err)
		}
		alice := newUser(t, o.pool, "alice@example.com")
		dev := newWorkspace(t, o.pool, "dev", alice)
		container := pendingContainer(t, o.pool, dev, newRelease(t, o.pool, dev, `{}`), 4000, 8*gib)
		plan(t, o)
		got := dbtest.One[string](t, o.pool, `
select h.instance_type || ' ' || h.market || ' ' || h.availability_zone_id
from hosts h join containers c on c.capacity_host_id = h.id where c.id = $1`, container)
		if want := "c6a.2xlarge spot " + c.want; got != want {
			t.Errorf("%s: bought %s, want %s", c.name, got, want)
		}
	}
}

func TestSpotPricesKeepTheLatestQuotePerZoneAndAFailedRegionKeepsItsPrices(t *testing.T) {
	t.Parallel()
	o, emulator, _ := launchFleet(t, compute.Fleet{})
	dbtest.Exec(t, o.pool, `insert into spot_prices values ('us-west-1', 'usw1-az3', 'm7i.large', 40000, now() - interval '20 minutes', now() - interval '20 minutes')`)
	emulator.On("DescribeSpotPriceHistory", func(call ec2fake.Call) ec2fake.Reply {
		if call.Form.Get("StartTime") == "" || call.Form.Get("ProductDescription.1") != "Linux/UNIX" {
			t.Errorf("DescribeSpotPriceHistory %v, want the current Linux price", call.Form)
		}
		switch zone := call.Form.Get("AvailabilityZoneId"); zone {
		case "use2-az1":
			return spotPriceReply(
				[4]string{"m7i.large", "0.031000", "2026-10-02T10:00:00Z", zone},
				[4]string{"m7i.large", "0.0331001", "2026-10-02T11:00:00Z", zone},
				[4]string{"m7i.xlarge", "0.066200", "2026-10-02T09:00:00Z", zone},
			)
		case "use2-az2":
			return spotPriceReply([4]string{"m7i.large", "0.029800", "2026-10-02T11:30:00Z", zone})
		}
		return ec2fake.Error(http.StatusServiceUnavailable, "Unavailable", "The service is unavailable")
	})
	emulator.On("GetSpotPlacementScores", func(ec2fake.Call) ec2fake.Reply { return placementScoreReply(nil) })

	stored, err := o.compute.RefreshSpotPrices(t.Context(), discard())
	if stored != 3 || err == nil || !strings.Contains(err.Error(), "us-west-1") {
		t.Fatalf("refresh stored %d (%v), want three us-east-2 prices and the us-west-1 failure", stored, err)
	}
	prices, err := o.compute.SpotPrices(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, p := range prices {
		got[p.ZoneID+"/"+p.InstanceType] = p.HourlyMicros
	}
	want := map[string]int64{
		"use2-az1/m7i.large": 33101, "use2-az1/m7i.xlarge": 66200, "use2-az2/m7i.large": 29800,
		"usw1-az3/m7i.large": 40000,
	}
	if len(got) != len(want) {
		t.Fatalf("prices %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("price %s = %d, want %d", k, got[k], v)
		}
	}
	dbtest.Exec(t, o.pool, "update spot_prices set observed_at = now() - interval '2 hours' where region = 'us-west-1'")
	prices, err = o.compute.SpotPrices(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range prices {
		if p.Region == "us-west-1" {
			t.Fatalf("price %+v observed two hours ago is still offered", p)
		}
	}
}

func TestAZoneAnotherAccountWasRefusedInCoolsForEveryAccount(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, zone, until, want string
	}{
		{"zone refused", "use2-az1", "10 minutes", "use2-az2"},
		{"refusal ended", "use2-az1", "-1 minute", "use2-az1"},
		{"no zone named, so the refusal is that account's alone", "", "10 minutes", "use2-az1"},
	} {
		o, emulator, _ := launchFleet(t, compute.Fleet{})
		prices := map[string]string{"use2-az1": "0.100000", "use2-az2": "0.110000"}
		emulator.On("DescribeSpotPriceHistory", func(call ec2fake.Call) ec2fake.Reply {
			zone := call.Form.Get("AvailabilityZoneId")
			if price, ok := prices[zone]; ok {
				return spotPriceReply([4]string{"c6a.2xlarge", price, "2026-10-07T12:00:00Z", zone})
			}
			return spotPriceReply()
		})
		emulator.On("GetSpotPlacementScores", func(ec2fake.Call) ec2fake.Reply { return placementScoreReply(nil) })
		if _, err := o.compute.RefreshSpotPrices(t.Context(), discard()); err != nil {
			t.Fatal(err)
		}
		dbtest.Exec(t, o.pool, `insert into capacity_cooldowns (connection_key, region, availability_zone_id, instance_type, market, until, cooled_for, reason)
values ($1, 'us-east-2', $2, 'c6a.2xlarge', 'spot', now() + $3::interval, interval '10 minutes', 'refused')`, uuid.NewString(), c.zone, c.until)
		alice := newUser(t, o.pool, "alice@example.com")
		dev := newWorkspace(t, o.pool, "dev", alice)
		container := pendingContainer(t, o.pool, dev, newRelease(t, o.pool, dev, `{}`), 4000, 8*gib)
		plan(t, o)
		got := dbtest.One[string](t, o.pool, `
select h.instance_type || ' ' || h.market || ' ' || h.availability_zone_id
from hosts h join containers c on c.capacity_host_id = h.id where c.id = $1`, container)
		if want := "c6a.2xlarge spot " + c.want; got != want {
			t.Errorf("%s: bought %s, want %s", c.name, got, want)
		}
	}
}
