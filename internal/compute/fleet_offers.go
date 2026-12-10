package compute

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/AmbientWare/lazycloud/internal/billing"
)

type OfferCooldown struct {
	Region       string
	ZoneID       string
	InstanceType string
	Market       Market
	Until        time.Time
	Quota        bool
}

type QuotaKey struct {
	Region string
	Class  QuotaClass
	Market Market
}

type VCPUQuota struct {
	Key   QuotaKey
	VCPUs int64
}

func QuotaUse(hosts []FleetHost, catalog []CatalogType) map[QuotaKey]int64 {
	used := map[QuotaKey]int64{}
	for _, h := range hosts {
		if h.resumable() {
			continue
		}
		if i := slices.IndexFunc(catalog, func(t CatalogType) bool { return t.Name == h.InstanceType }); i >= 0 {
			class, _ := QuotaClassOf(h.InstanceType)
			used[QuotaKey{Region: h.Region, Class: class, Market: h.Market}] += catalog[i].VCPUs()
		}
	}
	return used
}

func quotaRoom(quotas []VCPUQuota, used map[QuotaKey]int64) map[QuotaKey]int64 {
	room := map[QuotaKey]int64{}
	for _, q := range quotas {
		room[q.Key] = q.VCPUs - used[q.Key]
	}
	return room
}

type OfferInputs struct {
	Now                    time.Time
	Catalog                []CatalogType
	Networks               map[string]Network
	Images                 *NodeImages
	Spot                   []SpotQuote
	Cooldowns              []OfferCooldown
	Rates                  []billing.ComputeRate
	ReportedMemory         map[string]int64
	ZoneHosts              map[string]int
	ZoneTypes              map[string]map[string][]string
	Quotas                 []VCPUQuota
	QuotaUsed              map[QuotaKey]int64
	OwnerPays, WaiveMargin bool
	StorageRegion          string
	ReadBytes              map[ReserveMarket]int64
}

func (in OfferInputs) marketRead(m ReserveMarket) *VolumeRead {
	bytes, ok := in.ReadBytes[m]
	if !ok {
		return nil
	}
	return &VolumeRead{Region: in.StorageRegion, Bytes: bytes}
}

type FleetOffer struct {
	Type                       CatalogType
	Region                     string
	Zone                       string
	ZoneID                     string
	Market                     Market
	Usable                     FleetCapacity
	Hibernate                  bool
	HourlyMicros               int64
	StoppedMicros              int64
	TransferMicros, ReadMicros int64
	PlacementPenalty           int64
	Quota                      QuotaKey
}

const placementPenaltyPercentPerPoint = 4

const placementScoreEC2Refuses = 1

func (o FleetOffer) Key() string {
	return o.Region + "/" + o.ZoneID + "/" + o.Type.Name + "/" + string(o.Market)
}

func (o FleetOffer) ranked(micros int64) int64 { return micros * (100 + o.PlacementPenalty) / 100 }

func (o FleetOffer) running() int64 { return o.HourlyMicros + o.TransferMicros + o.ReadMicros }

func servingCost(p Policy) func(FleetOffer) int64 {
	return func(o FleetOffer) int64 { return o.ranked(o.running() * int64(p.CostHorizon/time.Second)) }
}

func reserveCost(p Policy) func(FleetOffer) int64 {
	return func(o FleetOffer) int64 {
		return o.ranked((o.StoppedMicros+o.ReadMicros)*int64(p.CostHorizon/time.Second) + o.HourlyMicros*int64(p.Provision/time.Second))
	}
}

type purchaseRejection string

const (
	rejectUnpricedCapacity   purchaseRejection = "capacity has no applicable customer rate"
	rejectInsufficientMargin purchaseRejection = "supplier cost exceeds the fleet purchase margin limit"
)

type rateIndex map[billing.RateClass]map[billing.GPUType]billing.ComputeRate

func indexRates(rates []billing.ComputeRate) rateIndex {
	index := rateIndex{}
	for _, r := range rates {
		if index[r.Class] == nil {
			index[r.Class] = map[billing.GPUType]billing.ComputeRate{}
		}
		index[r.Class][r.GPU] = r
	}
	return index
}

func marginRejection(p Policy, rates rateIndex, o FleetOffer, need Requirement) (purchaseRejection, bool) {
	class := billing.RateClassFor(need.Region != "" || need.Zone != "", need.Preemptible || o.Market == MarketSpot)
	rate, ok := rates[class][billing.GPUType(o.Type.GPU)]
	if !ok || o.Usable.CPUMillis <= 0 || o.Usable.MemoryBytes <= 0 {
		return rejectUnpricedCapacity, true
	}
	revenue := hourRevenue(rate, o.Usable)
	if revenue <= 0 {
		return rejectUnpricedCapacity, true
	}
	if o.HourlyMicros > revenue*(100-p.MarginPercent)/100_000 {
		return rejectInsufficientMargin, true
	}
	return "", false
}

func hourRevenue(rate billing.ComputeRate, capacity FleetCapacity) int64 {
	return int64(capacity.CPUMillis)*rate.CPUHour/1000 +
		capacity.MemoryBytes/gib*rate.MemoryGiBHour + capacity.MemoryBytes%gib*rate.MemoryGiBHour/gib +
		int64(capacity.GPUs)*rate.GPUCardHour
}

func cooled(cooldowns []OfferCooldown, now time.Time, region, zoneID, instanceType string, market Market) bool {
	class, _ := QuotaClassOf(instanceType)
	return slices.ContainsFunc(cooldowns, func(c OfferCooldown) bool {
		if c.Region != region || (c.ZoneID != "" && c.ZoneID != zoneID) || c.Market != market || !c.Until.After(now) {
			return false
		}
		cooledClass, ok := QuotaClassOf(c.InstanceType)
		return c.InstanceType == instanceType || (c.Quota && ok && cooledClass == class)
	})
}

type spotPool struct{ region, zoneID, instanceType string }

func freshSpot(p Policy, quotes []SpotQuote, now time.Time) map[spotPool]SpotQuote {
	fresh := make(map[spotPool]SpotQuote, len(quotes))
	for _, q := range quotes {
		if now.Sub(q.ObservedAt) > p.SpotPriceAge {
			continue
		}
		pool := spotPool{q.Region, q.ZoneID, q.InstanceType}
		if best, ok := fresh[pool]; !ok || q.ObservedAt.After(best.ObservedAt) {
			fresh[pool] = q
		}
	}
	return fresh
}

type scoreRange struct{ best, worst int }

func placementRanges(p Policy, in OfferInputs) map[string]scoreRange {
	shapes := map[string]string{}
	for _, t := range in.Catalog {
		shapes[t.Name] = placementShape(t)
	}
	ranges := map[string]scoreRange{}
	for _, q := range in.Spot {
		shape, ok := shapes[q.InstanceType]
		if !ok || q.PlacementScore == 0 || in.Now.Sub(q.ObservedAt) > p.SpotPriceAge {
			continue
		}
		r, seen := ranges[shape]
		if !seen {
			r = scoreRange{best: q.PlacementScore, worst: q.PlacementScore}
		}
		ranges[shape] = scoreRange{best: max(r.best, q.PlacementScore), worst: min(r.worst, q.PlacementScore)}
	}
	return ranges
}

func placementPenalty(ranges map[string]scoreRange, shape string, score int) int64 {
	r, scored := ranges[shape]
	if !scored {
		return 0
	}
	if score == 0 {
		score = r.worst
	}
	return placementPenaltyPercentPerPoint * int64(r.best-score)
}

// RankOffers lists the offers that can host need, best first: by the need's
// GPU preference, a reserve's held cost, ranked hourly cost, fewest hosts in
// the zone, then key. It drops offers that are cooling, over a known vCPU
// quota, outside the need's region, zone or market, or below the purchase
// margin unless the owner pays or the loss is waived. A reserve offer is no
// larger than LargestShape.Cap.
func RankOffers(p Policy, need Requirement, reserve bool, in OfferInputs) []FleetOffer {
	rates := indexRates(in.Rates)
	scores := placementRanges(p, in)
	spot := freshSpot(p, in.Spot, in.Now)
	room := quotaRoom(in.Quotas, in.QuotaUsed)
	gpus := need.GPUsNeeded()
	markets := []Market{MarketOnDemand}
	if need.Preemptible {
		markets = []Market{MarketSpot, MarketOnDemand}
	}
	var offers []FleetOffer
	for _, region := range slices.Sorted(maps.Keys(in.Networks)) {
		network := in.Networks[region]
		if need.Region != "" && ProductRegion(region) != need.Region {
			continue
		}
		for _, subnet := range network.Subnets {
			if need.Zone != "" && subnet.Zone != need.Zone && subnet.ZoneID != need.Zone {
				continue
			}
			for _, t := range in.Catalog {
				onDemand, sold := t.OnDemandMicros(region)
				if _, imaged := in.Images.of(region, t); !imaged {
					continue
				}
				if zones, known := in.ZoneTypes[region]; known && !slices.Contains(zones[subnet.ZoneID], t.Name) {
					continue
				}
				if !sold || (gpus > 0) != (t.GPUCount > 0) || t.GPUCount < gpus || (gpus > 0 && !GPUAccepted(need.GPUs, t.GPU)) ||
					(t.GPU != "" && !in.OwnerPays && !billing.GPUEnabled(t.GPU)) {
					continue
				}
				usable := t.Usable(in.ReportedMemory[t.Name])
				if !usable.Covers(FleetCapacity{CPUMillis: need.CPUMillis, MemoryBytes: need.MemoryBytes, GPUs: gpus}) || t.DiskSlots() < need.Disks ||
					reserve && !p.LargestShape.Cap.Covers(usable) {
					continue
				}
				for _, market := range markets {
					hibernate := reserve && hibernates(t)
					disk := t.volumesMicros(region, hibernate, reserve)
					compute, penalty := onDemand, int64(0)
					if market == MarketSpot {
						q, quoted := spot[spotPool{region, subnet.ZoneID, t.Name}]
						if !quoted {
							continue
						}
						if q.PlacementScore != 0 && q.PlacementScore <= placementScoreEC2Refuses {
							continue
						}
						compute = q.HourlyMicros
						penalty = placementPenalty(scores, placementShape(t), q.PlacementScore)
					}
					class, _ := QuotaClassOf(t.Name)
					quota := QuotaKey{Region: region, Class: class, Market: market}
					if left, known := room[quota]; cooled(in.Cooldowns, in.Now, region, subnet.ZoneID, t.Name, market) || (known && left < t.VCPUs()) {
						continue
					}
					o := FleetOffer{
						Type: t, Region: region, Zone: subnet.Zone, ZoneID: subnet.ZoneID, Market: market, Usable: usable,
						Hibernate: hibernate, HourlyMicros: compute + disk + ratesIn(region).ipv4Hour, StoppedMicros: disk,
						TransferMicros: transferMicros(in.StorageRegion, region, t), ReadMicros: readMicros(p, need.Read, region),
						PlacementPenalty: penalty, Quota: quota,
					}
					if why, rejected := marginRejection(p, rates, o, need); rejected && !in.OwnerPays &&
						(!in.WaiveMargin || why != rejectInsufficientMargin) {
						continue
					}
					offers = append(offers, o)
				}
			}
		}
	}
	type rankedOffer struct {
		gpu, zoneHosts int
		kept, cost     int64
		key            string
	}
	ranks := make([]rankedOffer, len(offers))
	order := make([]int, len(offers))
	for i, o := range offers {
		ranks[i] = rankedOffer{gpu: GPURank(need.GPUs, o.Type.GPU), zoneHosts: in.ZoneHosts[o.ZoneID], cost: o.ranked(o.running()), key: o.Key()}
		if reserve {
			ranks[i].kept = reserveCost(p)(o)
		}
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int {
		ra, rb := ranks[a], ranks[b]
		return cmp.Or(cmp.Compare(ra.gpu, rb.gpu), cmp.Compare(ra.kept, rb.kept), cmp.Compare(ra.cost, rb.cost), cmp.Compare(ra.zoneHosts, rb.zoneHosts),
			strings.Compare(ra.key, rb.key))
	})
	sorted := make([]FleetOffer, len(offers))
	for i, n := range order {
		sorted[i] = offers[n]
	}
	return sorted
}

func sizeRefs(p Policy, need Requirement, reserve bool, in OfferInputs) []FleetOffer {
	if len(need.GPUs) == 0 {
		return nil
	}
	in.Cooldowns, in.Quotas = nil, nil
	var refs []FleetOffer
	for _, o := range RankOffers(p, need, reserve, in) {
		if !slices.ContainsFunc(refs, func(r FleetOffer) bool { return r.Type.Name == o.Type.Name && r.Market == o.Market }) {
			refs = append(refs, o)
		}
	}
	return refs
}

func availableSoon(p Policy, in OfferInputs) OfferInputs {
	batchEnd := in.Now.Add(p.Batch.Max)
	in.Now = batchEnd
	return in
}

func (p Policy) sized(o FleetOffer, holds FleetCapacity, disks int, refs, available []FleetOffer) bool {
	if o.Type.GPU == "" {
		return true
	}
	sizeCap := p.LargestShape.Cap.Upper(holds)
	alternativeFits := func(r FleetOffer) bool {
		sameModelOtherType := r.Type.Name != o.Type.Name && r.Market == o.Market && r.Type.GPU == o.Type.GPU
		return sameModelOtherType && r.Usable.Covers(holds) && r.Type.DiskSlots() >= disks
	}
	offeredSoon := func(r FleetOffer) bool {
		return slices.ContainsFunc(available, func(a FleetOffer) bool { return a.Type.Name == r.Type.Name && a.Market == r.Market })
	}
	return !slices.ContainsFunc(refs, func(r FleetOffer) bool {
		if !alternativeFits(r) {
			return false
		}
		fewerCards := r.Type.GPUCount < o.Type.GPUCount
		withinCapWhereOfferIsNot := sizeCap.Covers(r.Usable) && !sizeCap.Covers(o.Usable)
		smallerAvailableSoon := o.Usable.Covers(r.Usable) && offeredSoon(r)
		return fewerCards || withinCapWhereOfferIsNot || smallerAvailableSoon
	})
}

const hibernationRAMLimit = 32 * gib

func hibernates(t CatalogType) bool {
	return t.Hibernates && t.MemoryBytes <= hibernationRAMLimit
}

func boolOrder(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return 1
	}
	return -1
}
