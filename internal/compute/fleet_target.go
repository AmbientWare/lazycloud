package compute

import (
	"slices"
	"strings"
	"time"

	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/cpu"
)

type LoadPeak struct {
	Load FleetCapacity `json:"load"`
	At   time.Time     `json:"at"`
}

func (p LoadPeak) riseNowFallAfter(window time.Duration, value FleetCapacity, now time.Time) LoadPeak {
	unchanged := value == p.Load
	rises := value.Covers(p.Load)
	expired := now.Sub(p.At) >= window
	switch {
	case unchanged:
		return p
	case rises || expired:
		return LoadPeak{Load: value, At: now}
	}
	return LoadPeak{Load: p.Load.Upper(value), At: p.At}
}

type MarketHolds struct {
	Running    LoadPeak  `json:"running"`
	Stopped    LoadPeak  `json:"stopped"`
	ShortSince time.Time `json:"short_since"`
}

type marketTarget struct {
	m                     ReserveMarket
	load                  FleetCapacity
	want                  FleetCapacity
	arriving              bool
	holds                 MarketHolds
	headroom, floor, part FleetCapacity
	heldParts, wantParts  []FleetCapacity
	largest               FleetCapacity
	largestDisks          int
	loaded                bool
}

func (ps *pass) targets(items []coverItem) []*marketView {
	markets := ps.p.Markets()
	known := len(markets)
	add := func(m ReserveMarket) {
		if !slices.Contains(markets, m) {
			markets = append(markets, m)
		}
	}
	for _, h := range ps.hosts {
		add(h.market())
	}
	for _, it := range items {
		add(it.market)
	}
	slices.SortStableFunc(markets[known:], func(a, b ReserveMarket) int { return strings.Compare(a.String(), b.String()) })
	views := make([]*marketView, 0, len(markets))
	for _, m := range markets {
		v := &marketView{marketTarget: ps.target(m, items), retired: map[HostID]bool{}}
		ps.byMarket[m] = v
		views = append(views, v)
	}
	return views
}

func (ps *pass) target(m ReserveMarket, items []coverItem) marketTarget {
	t := marketTarget{m: m, load: ps.marketLoad(m)}
	largest, disks := ps.s.Recent[m], ps.s.RecentDisks[m]
	for _, it := range items {
		if it.market == m {
			t.load = t.load.Plus(reservedShape(it.need))
			largest, disks = largest.Upper(reservedShape(it.need)), max(disks, it.need.Disks)
		}
	}
	r := ps.p.Reserve(m)
	floor := r.Warm.Floor
	warm := floor.Upper(t.load.Percent(r.Warm.LoadPercent))
	if !floor.Empty() {
		floor = floor.Upper(ps.s.Started[m].Lower(ps.p.LargestShape.Cap))
		warm = floor.Upper(t.load.Percent(r.Warm.LoadPercent)).Upper(ps.s.Burst[m])
	}
	if m.spotCPU() && r.Warm != (HeadroomTarget{}) {
		arrivals := floor.Plus(ps.s.Arrived[m])
		t.arriving = !ps.s.Arrived[m].Empty() && arrivals.Covers(warm)
		warm = warm.Upper(arrivals)
	}
	t.want = t.load.Plus(warm)
	t.holds.Running = ps.s.Holds[m].Running.riseNowFallAfter(ps.p.Keep, t.want, ps.s.Now)
	t.headroom, t.floor = warm, floor
	stopped := r.Stopped.Of(t.load)
	if r.FitLargest {
		t.largest, t.largestDisks = ps.p.LargestShape.of(m, largest, disks, ps.s.Offers.Catalog)
		stopped = stopped.Upper(r.Stopped.Floor.Plus(t.largest))
	}
	t.holds.Stopped = ps.s.Holds[m].Stopped.riseNowFallAfter(ps.p.CostHorizon, stopped, ps.s.Now)
	t.holds.ShortSince = ps.s.Holds[m].ShortSince
	t.part = t.largest
	if t.part.Empty() {
		t.part = t.floor.Lower(ps.p.LargestShape.Cap)
	}
	t.heldParts = split(t.holds.Running.Load.Minus(t.load).Clamp(), t.part)
	t.wantParts = split(t.headroom, t.part)
	t.loaded = r.FitLargest && !r.Stopped.Floor.Plus(t.largest).Covers(t.holds.Stopped.Load)
	return t
}

func (ps *pass) marketLoad(m ReserveMarket) FleetCapacity {
	var load FleetCapacity
	for _, h := range ps.hosts {
		if h.market() == m {
			load = load.Plus(h.Load.Minus(h.Packed))
		}
		if m.spotCPU() {
			load = load.Plus(h.Packed)
		}
	}
	return load
}

func split(c, bound FleetCapacity) []FleetCapacity {
	if c.Empty() {
		return nil
	}
	n := int64(1)
	for _, d := range [][2]int64{{int64(c.CPUMillis), int64(bound.CPUMillis)}, {c.MemoryBytes, bound.MemoryBytes}, {int64(c.GPUs), int64(bound.GPUs)}} {
		if d[1] > 0 {
			n = max(n, arith.CeilDiv(d[0], d[1]))
		}
	}
	up := func(v int64) int64 { return arith.CeilDiv(v, n) }
	part := FleetCapacity{CPUMillis: cpu.Millis(up(int64(c.CPUMillis))), MemoryBytes: up(c.MemoryBytes), GPUs: int(up(int64(c.GPUs)))}
	return slices.Repeat([]FleetCapacity{part}, int(n))
}

func unplaced(rooms, parts []FleetCapacity) []FleetCapacity {
	rooms = slices.Clone(rooms)
	var out []FleetCapacity
	for _, part := range parts {
		i := slices.IndexFunc(rooms, func(r FleetCapacity) bool { return r.Covers(part) })
		if i < 0 {
			out = append(out, part)
			continue
		}
		rooms[i] = rooms[i].Minus(part)
	}
	return out
}

func placesAll(rooms, parts []FleetCapacity) bool { return len(unplaced(rooms, parts)) == 0 }

func total(parts []FleetCapacity) FleetCapacity {
	var out FleetCapacity
	for _, p := range parts {
		out = out.Plus(p)
	}
	return out
}
