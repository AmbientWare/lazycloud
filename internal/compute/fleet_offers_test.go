package compute

import (
	"slices"
	"testing"
	"time"

	"github.com/AmbientWare/lazycloud/internal/billing"
)

var offerNow = time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)

func oneZone(zone, zoneID string) Network {
	return Network{Subnets: []Subnet{{ID: "subnet-" + zoneID, Zone: zone, ZoneID: zoneID}}}
}

func fleetRates(t *testing.T) []billing.ComputeRate {
	t.Helper()
	rates, err := billing.FleetComputeRates(offerNow)
	if err != nil {
		t.Fatal(err)
	}
	return rates
}

func offerInputs(t *testing.T) OfferInputs {
	return OfferInputs{
		Now: offerNow, Catalog: Catalog(false), Rates: fleetRates(t), StorageRegion: "us-east-1",
		Networks: map[string]Network{"us-east-2": oneZone("us-east-2a", "use2-az1")},
	}
}

func TestArm64PoolTypesAreOfferedOnlyToDatabasesAndDatabasesOnlyThem(t *testing.T) {
	t.Parallel()
	in := offerInputs(t)
	in.OwnerPays = true
	for _, database := range []bool{false, true} {
		in.Catalog = Catalog(database)
		offers := RankOffers(DefaultPolicy(), Requirement{CPUMillis: 1000, MemoryBytes: 2 * gib, Database: database}, false, in)
		if len(offers) == 0 {
			t.Fatalf("a requirement with database %v got no offer", database)
		}
		for _, o := range offers {
			if o.Type.DatabasePool != database || (o.Type.Architecture == "arm64") != database {
				t.Errorf("a requirement with database %v was offered %s (%s)", database, o.Type.Name, o.Type.Architecture)
			}
		}
	}
}

func comingSoonGPU(t *testing.T) string {
	t.Helper()
	for _, m := range billing.GPUModels() {
		if !m.Enabled && slices.ContainsFunc(FleetCatalog(), func(c CatalogType) bool { return c.GPU == string(m.Type) }) {
			return string(m.Type)
		}
	}
	t.Skip("the rate card lists no coming-soon model the catalog sells")
	return ""
}

func enabledGPU(t *testing.T) string {
	t.Helper()
	for _, m := range billing.GPUModels() {
		if m.Enabled && slices.ContainsFunc(FleetCatalog(), func(c CatalogType) bool { return c.GPU == string(m.Type) }) {
			return string(m.Type)
		}
	}
	t.Skip("the rate card enables no model the catalog sells")
	return ""
}

func TestOffersPreferTheStorageRegionUntilAnotherIsCheaperAllIn(t *testing.T) {
	t.Parallel()
	in := offerInputs(t)
	in.Catalog = []CatalogType{mustType(t, "m7i.large")}
	in.Networks = map[string]Network{
		"us-east-1": oneZone("us-east-1a", "use1-az1"),
		"us-east-2": oneZone("us-east-2a", "use2-az1"),
		"us-west-2": oneZone("us-west-2a", "usw2-az1"),
	}
	quote := func(eastTwo, westTwo int64) []SpotQuote {
		return []SpotQuote{
			{Region: "us-east-1", ZoneID: "use1-az1", InstanceType: "m7i.large", HourlyMicros: 40_000, ObservedAt: offerNow},
			{Region: "us-east-2", ZoneID: "use2-az1", InstanceType: "m7i.large", HourlyMicros: eastTwo, ObservedAt: offerNow},
			{Region: "us-west-2", ZoneID: "usw2-az1", InstanceType: "m7i.large", HourlyMicros: westTwo, ObservedAt: offerNow},
		}
	}
	need := Requirement{Preemptible: true}
	first := func() string {
		offers := RankOffers(DefaultPolicy(), need, false, in)
		if len(offers) == 0 {
			t.Fatal("no offers")
		}
		return offers[0].Region
	}
	const price = 40_000
	in.Spot = quote(price, price)
	if got := first(); got != "us-east-1" {
		t.Fatalf("equal compute prices bought %s, want us-east-1", got)
	}
	allIn := map[string]int64{}
	for _, o := range RankOffers(DefaultPolicy(), need, false, in) {
		if o.Market == MarketSpot {
			allIn[o.Region] = o.running()
		}
	}
	east2, west2 := price-(allIn["us-east-2"]-allIn["us-east-1"]), price-(allIn["us-west-2"]-allIn["us-east-1"])
	in.Spot = quote(east2+1, west2+1)
	if got := first(); got != "us-east-1" {
		t.Fatalf("compute cheaper by less than its transfer bought %s, want us-east-1", got)
	}
	in.Spot = quote(east2-1, west2+1)
	if got := first(); got != "us-east-2" {
		t.Fatalf("us-east-2 cheaper all-in lost to %s", got)
	}
	in.Spot = quote(east2-1, west2-2)
	if got := first(); got != "us-west-2" {
		t.Fatalf("us-west-2 cheaper all-in lost to %s", got)
	}

	for _, o := range RankOffers(DefaultPolicy(), Requirement{}, false, in) {
		compute, _ := o.Type.OnDemandMicros(o.Region)
		if o.StoppedMicros <= 0 || o.HourlyMicros <= compute+o.StoppedMicros || (o.TransferMicros == 0) != (o.Region == "us-east-1") {
			t.Errorf("%s costs %d an hour (%d stopped, %d transfer), want compute, volumes and address, with transfer apart and only outside the storage region",
				o.Key(), o.HourlyMicros, o.StoppedMicros, o.TransferMicros)
		}
	}

	in.Networks = map[string]Network{
		"us-east-1": oneZone("us-east-1a", "use1-az1"),
		"us-east-2": {Subnets: []Subnet{{ID: "a", Zone: "us-east-2a", ZoneID: "use2-az1"}, {ID: "b", Zone: "us-east-2b", ZoneID: "use2-az2"}}},
	}
	in.ZoneHosts = map[string]int{"use2-az1": 3, "use2-az2": 1, "use1-az1": 5}
	emptierZoneAtEqualCost := []string{"us-east-1/use1-az1/m7i.large/on_demand", "us-east-2/use2-az2/m7i.large/on_demand", "us-east-2/use2-az1/m7i.large/on_demand"}
	if got := offerKeys(RankOffers(DefaultPolicy(), Requirement{}, false, in)); !slices.Equal(got, emptierZoneAtEqualCost) {
		t.Fatalf("order %v, want %v", got, emptierZoneAtEqualCost)
	}

	in = offerInputs(t)
	in.Networks = map[string]Network{
		"us-east-1": {Subnets: []Subnet{{ID: "a", Zone: "us-east-1a", ZoneID: "use1-az6"}, {ID: "b", Zone: "us-east-1b", ZoneID: "use1-az1"}}},
		"us-west-2": oneZone("us-west-2a", "usw2-az2"),
	}
	l4 := mustType(t, "g6.2xlarge")
	in.Catalog, in.OwnerPays = []CatalogType{l4}, true
	zonePrices := func(east6, east1, west int64) []SpotQuote {
		quotes := []SpotQuote{
			{Region: "us-east-1", ZoneID: "use1-az6", HourlyMicros: east6},
			{Region: "us-east-1", ZoneID: "use1-az1", HourlyMicros: east1},
			{Region: "us-west-2", ZoneID: "usw2-az2", HourlyMicros: west},
		}
		for i := range quotes {
			quotes[i].InstanceType, quotes[i].ObservedAt = "g6.2xlarge", offerNow
		}
		return quotes
	}
	need = Requirement{Preemptible: true, GPUs: []string{l4.GPU}, CPUMillis: 2000, MemoryBytes: 12 * gib}
	firstZone := func() string {
		offers := RankOffers(DefaultPolicy(), need, false, in)
		if len(offers) == 0 {
			t.Fatal("no offers")
		}
		return offers[0].ZoneID
	}
	const gpuPrice = 400_000
	in.Spot = zonePrices(gpuPrice, gpuPrice, gpuPrice)
	allIn = map[string]int64{}
	for _, o := range RankOffers(DefaultPolicy(), need, false, in) {
		if o.Market == MarketSpot {
			allIn[o.ZoneID] = o.running()
		}
	}
	in.Spot = zonePrices(gpuPrice, gpuPrice+1, gpuPrice-(allIn["usw2-az2"]-allIn["use1-az6"])-1)
	if got := firstZone(); got != "usw2-az2" {
		t.Fatalf("work that reads no volume bought in %s, want the cheapest compute in usw2-az2", got)
	}
	need.Read = &VolumeRead{Region: "us-east-1", Bytes: 16_000_000_000}
	if got := firstZone(); got != "use1-az6" {
		t.Fatalf("work that reads a volume in us-east-1 bought in %s, want use1-az6", got)
	}
	in.Cooldowns = []OfferCooldown{{Region: "us-east-1", ZoneID: "use1-az6", InstanceType: "g6.2xlarge", Market: MarketSpot, Until: offerNow.Add(time.Hour)}}
	if got := firstZone(); got != "use1-az1" {
		t.Fatalf("with use1-az6 refused the read bought in %s, want use1-az1", got)
	}
}

func TestPurchaseMarginKeepsThePolicysShareOfRateCardRevenue(t *testing.T) {
	t.Parallel()
	p := DefaultPolicy()
	rates := indexRates(fleetRates(t))
	usable := mustType(t, "m6a.8xlarge").Usable(0)
	revenue := func(class billing.RateClass, gpu billing.GPUType, cards int) int64 {
		r := rates[class][gpu]
		return int64(usable.CPUMillis)*r.CPUHour/1000 + usable.MemoryBytes/gib*r.MemoryGiBHour +
			usable.MemoryBytes%gib*r.MemoryGiBHour/gib + int64(cards)*r.GPUCardHour
	}
	ceiling := func(revenue int64) int64 { return revenue * (100 - p.MarginPercent) / 100_000 }
	gpu := string(billing.GPUModels()[0].Type)
	cases := []struct {
		name        string
		market      Market
		preemptible bool
		region      string
		gpu         string
		cards       int
		class       billing.RateClass
	}{
		{"Spot", MarketSpot, true, "", "", 0, billing.ClassAuto},
		{"on-demand", MarketOnDemand, false, "", "", 0, billing.ClassNonPreemptible},
		{"Spot-tolerant work on on-demand keeps its lower rate", MarketOnDemand, true, "", "", 0, billing.ClassAuto},
		{"on-demand GPU", MarketOnDemand, false, "", gpu, 1, billing.ClassNonPreemptible},
		{"Spot work pinned to a region pays the pinned rate", MarketSpot, true, "us-west", "", 0, billing.ClassPinned},
	}
	for _, c := range cases {
		limit := ceiling(revenue(c.class, billing.GPUType(c.gpu), c.cards))
		o := FleetOffer{Type: CatalogType{GPU: c.gpu, GPUCount: c.cards}, Market: c.market, Usable: usable}
		o.Usable.GPUs = c.cards
		o.HourlyMicros = limit
		need := Requirement{Preemptible: c.preemptible, Region: c.region}
		if reason, rejected := marginRejection(p, rates, o, need); rejected {
			t.Errorf("%s at its ceiling %d: %s", c.name, limit, reason)
		}
		o.HourlyMicros = limit + 1
		if reason, _ := marginRejection(p, rates, o, need); reason != rejectInsufficientMargin {
			t.Errorf("%s over its ceiling: %q", c.name, reason)
		}
	}
	unpriced := FleetOffer{Type: CatalogType{GPU: "unpriced", GPUCount: 1}, Market: MarketOnDemand, Usable: usable, HourlyMicros: 1}
	if reason, _ := marginRejection(p, rates, unpriced, Requirement{}); reason != rejectUnpricedCapacity {
		t.Fatalf("unpriced GPU: %q", reason)
	}
}

func mustType(t *testing.T, name string) CatalogType {
	t.Helper()
	typ, ok := CatalogTypeNamed(name)
	if !ok {
		t.Fatalf("no catalog type %s", name)
	}
	return typ
}

func offerKeys(offers []FleetOffer) []string {
	keys := make([]string, len(offers))
	for i, o := range offers {
		keys[i] = o.Key()
	}
	return keys
}

func TestAConnectionPaysItsOwnHostsAndThePlatformBuysOnlyWhatARatePrices(t *testing.T) {
	t.Parallel()
	in := offerInputs(t)
	in.Rates = nil
	need := Requirement{CPUMillis: 1000, MemoryBytes: gib}
	if offers := RankOffers(DefaultPolicy(), need, false, in); len(offers) != 0 {
		t.Fatalf("the platform bought %d offers no rate prices", len(offers))
	}
	in.OwnerPays = true
	if offers := RankOffers(DefaultPolicy(), need, false, in); len(offers) == 0 {
		t.Fatal("a connected account got no offers")
	}

	in = offerInputs(t)
	in.Networks = map[string]Network{"us-east-1": oneZone("us-east-1a", "use1-az1")}
	soon := comingSoonGPU(t)
	need = Requirement{GPUs: []string{soon, GPUAny}, CPUMillis: 1000, MemoryBytes: gib}
	offers := RankOffers(DefaultPolicy(), need, false, in)
	if len(offers) == 0 {
		t.Fatal("no offer for any model")
	}
	for _, o := range offers {
		if !billing.GPUEnabled(o.Type.GPU) {
			t.Fatalf("the platform offered %s, a model it does not sell yet", o.Key())
		}
	}
	in.OwnerPays = true
	if offers := RankOffers(DefaultPolicy(), need, false, in); len(offers) == 0 || offers[0].Type.GPU != soon {
		t.Fatalf("connected account offers %v, want %s first", offerKeys(offers), soon)
	}
}
