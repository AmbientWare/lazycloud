package compute

import (
	"cmp"
	"slices"
	"strings"
	"time"
)

func (ps *pass) keep(v *marketView) {
	var ready, rooms []FleetCapacity
	for _, n := range ps.planned {
		if n.market == v.m && !n.reserve {
			v.capacity = v.capacity.Plus(n.offer.Usable)
			rooms = append(rooms, n.offer.Usable.Minus(n.holds).Clamp())
		}
	}
	for _, h := range ps.keepOrder(v) {
		surplus := v.covered.Covers(v.holds.Running.Load) && placesAll(ready, v.heldParts)
		if h.Requested {
			surplus = v.capacity.Covers(v.want) && placesAll(rooms, v.wantParts)
		}
		if !ps.stays(*h) && surplus {
			ps.leave(v, h)
			continue
		}
		v.kept = append(v.kept, h)
		v.capacity, rooms = v.capacity.Plus(h.Usable), append(rooms, h.room())
		switch {
		case !serving(*h):
		case ps.leaving(v, *h):
			v.covered = v.covered.Plus(h.Load)
		default:
			v.covered, ready = v.covered.Plus(h.Usable), append(ready, h.room())
		}
	}
	v.unplaced = unplaced(rooms, v.wantParts)
}

func (ps *pass) stays(h FleetHost) bool {
	return busy(h) || ps.claimed[h.ID] || starting(h) && !h.Requested || h.UpdateDue || h.Requested && h.Replaces != nil
}

func (ps *pass) leaving(v *marketView, h FleetHost) bool {
	return h.Slept && ps.stays(h) || len(ps.inMarket(v.m, func(r FleetHost) bool { return r.Replaces != nil && *r.Replaces == h.ID })) > 0
}

func (ps *pass) keepOrder(v *marketView) []*FleetHost {
	out := ps.inMarket(v.m, func(h FleetHost) bool { return !h.reserve() && (serving(h) || starting(h) || h.Requested) })
	slices.SortStableFunc(out, func(a, b *FleetHost) int {
		return cmp.Or(boolOrder(!ps.stays(*a), !ps.stays(*b)), boolOrder(a.Requested, b.Requested), boolOrder(a.Slept, b.Slept), ps.retention(a, b))
	})
	return out
}

func (ps *pass) returnable(h FleetHost) bool {
	_, catalogued := ps.typeNamed(h.InstanceType)
	return catalogued && h.Stoppable && !h.Protected
}

func (ps *pass) leave(v *marketView, h *FleetHost) {
	if h.Requested {
		ps.act(FleetAction{Kind: ActionCancel, Reason: ReasonUnclaimed, Market: v.m, Host: new(h.ID)})
		return
	}
	var short *ActionReason
	switch {
	case !ps.returnable(*h):
	case !ps.reserveSupply(v, h.ID).Covers(v.holds.Stopped.Load):
		short = new(ReasonReserve)
	case ps.fitsLargest(v, *h) && !ps.holdsLargest(v, h.ID):
		short = new(ReasonLargest)
	}
	if ps.reserveRoom > 0 && short != nil {
		mode := ReserveStop
		if t, _ := ps.typeNamed(h.InstanceType); h.HibernationConfigured && hibernates(t) {
			mode = ReserveHibernate
		}
		h.State, h.ReserveMode = FleetPreparing, new(mode)
		ps.reserveRoom--
		ps.act(FleetAction{Kind: ActionReturnToReserve, Reason: *short, Market: v.m, Host: new(h.ID), Mode: new(mode)})
		return
	}
	h.State = FleetDraining
	ps.act(FleetAction{Kind: ActionDrain, Reason: ReasonIdle, Market: v.m, Host: new(h.ID)})
}

func (ps *pass) grow(v *marketView) {
	parts := total(v.unplaced)
	need := CoverNeed{Aggregate: v.want.Minus(v.capacity).Clamp().Minus(parts).Clamp()}
	for _, part := range v.unplaced {
		need.Items = append(need.Items, CoverItem{Shape: part, Count: 1})
	}
	if needMet(need) {
		v.holds.ShortSince = time.Time{}
		return
	}
	if v.holds.ShortSince.IsZero() {
		v.holds.ShortSince = ps.s.Now
	}
	v.shortfall = need.Aggregate.Plus(parts)
	running := totalOf(v.kept, func(h *FleetHost) FleetCapacity { return h.Load })
	taken := v.floor.Covers(v.shortfall) && v.capacity.Covers(v.want.Minus(running).Clamp())
	switch {
	case ps.waiting[v.m]:
		v.runningReason = WaitDemand
		return
	case taken && !v.arriving && ps.s.Now.Sub(v.holds.ShortSince) < ps.p.Keep:
		v.runningReason = WaitKeep
		return
	case ps.hostRoom <= 0 || ps.room(v.m) <= 0:
		v.runningReason = ps.shortReason(v.m, shapeNeed(v.m, v.shortfall), false)
		return
	}
	for _, h := range ps.resumesFor(v, &need) {
		ps.resume(v.m, h, growReason(need), nil)
	}
	if needMet(need) {
		v.shortfall = FleetCapacity{}
		return
	}
	if ps.batching() {
		v.runningReason = WaitBatch
		return
	}
	result := ps.buyHeadroom(v, need)
	v.shortfall = need.Aggregate.Minus(result.Supplied).Clamp()
	for _, it := range result.UnmetItems {
		v.shortfall = v.shortfall.Plus(it.Shape.Times(it.Count))
	}
	if !v.shortfall.Empty() {
		v.runningReason = ps.shortReason(v.m, shapeNeed(v.m, v.shortfall), false)
	}
}

func needMet(need CoverNeed) bool { return len(need.Items) == 0 && need.Aggregate.Empty() }

func growReason(need CoverNeed) ActionReason {
	if len(need.Items) > 0 {
		return ReasonFloor
	}
	return ReasonLoad
}

func (ps *pass) resumesFor(v *marketView, need *CoverNeed) []*FleetHost {
	ready := ps.inMarket(v.m, func(h FleetHost) bool { return ps.ready(h, false) })
	slices.SortStableFunc(ready, ps.retention)
	var out []*FleetHost
	for _, h := range ready {
		if needMet(*need) || ps.hostRoom <= 0 || ps.room(v.m) <= 0 {
			break
		}
		room, rest := h.Usable, make([]CoverItem, 0, len(need.Items))
		for _, it := range need.Items {
			if room.Covers(it.Shape) {
				room = room.Minus(it.Shape)
				continue
			}
			rest = append(rest, it)
		}
		if len(rest) == len(need.Items) && need.Aggregate.Empty() || !ps.leavesLarge(*h) || !ps.resumePays(h, *need) {
			continue
		}
		out = append(out, h)
		need.Items, need.Aggregate = rest, need.Aggregate.Minus(room).Clamp()
	}
	return out
}

func (ps *pass) buyHeadroom(v *marketView, need CoverNeed) CoverResult {
	r := ps.marketRanking(v.m, false)
	buy := func(offers []FleetOffer, need CoverNeed) CoverResult {
		result := Cover(offers, need, servingCost(ps.p), ps.limits(min(ps.room(v.m), ps.hostRoom), r))
		for _, node := range result.Nodes {
			holds := node.Offer.Usable.Lower(need.Aggregate)
			for i, n := range node.Placed {
				if n > 0 {
					holds = holds.Upper(need.Items[i].Shape)
				}
			}
			ps.buy(v.m, node.Offer, ActionBuy, growReason(need), holds, nil, nil)
		}
		return result
	}
	if v.m.GPU != "" {
		return buy(slices.DeleteFunc(slices.Clone(r.offers), func(o FleetOffer) bool { return !ps.p.sized(o, v.largest, v.largestDisks, r.refs, r.soon) }), need)
	}
	if !v.m.spotCPU() {
		return buy(r.offers, need)
	}
	least := v.headroom.Lower(ps.p.LargestShape.Cap)
	result := buy(slices.DeleteFunc(slices.Clone(r.offers), func(o FleetOffer) bool { return !o.Usable.Covers(least) }), need)
	if result.Complete(need) {
		return result
	}
	rest := buy(r.offers, CoverNeed{Items: result.UnmetItems, Aggregate: need.Aggregate.Minus(result.Supplied).Clamp()})
	return CoverResult{Nodes: append(result.Nodes, rest.Nodes...), UnmetItems: rest.UnmetItems, Supplied: result.Supplied.Plus(rest.Supplied)}
}

func (ps *pass) counted(v *marketView) func(FleetHost) bool {
	return func(h FleetHost) bool {
		return h.reserve() && !h.Protected && !v.retired[h.ID]
	}
}

func (ps *pass) reserveSupply(v *marketView, skip HostID) FleetCapacity {
	counted := ps.counted(v)
	return totalOf(ps.inMarket(v.m, func(h FleetHost) bool { return h.ID != skip && counted(h) }), func(h *FleetHost) FleetCapacity { return h.Usable })
}

func (ps *pass) dueBackSupply(v *marketView) FleetCapacity {
	return totalOf(ps.inMarket(v.m, func(h FleetHost) bool { return ps.dueBack(v, h) }), func(h *FleetHost) FleetCapacity { return h.Usable })
}

func (ps *pass) dueBack(v *marketView, h FleetHost) bool {
	if !serving(h) && !starting(h) || !ps.returnable(h) {
		return false
	}
	if ps.p.Reserve(v.m).AwaitReturn {
		return true
	}
	return h.Slept && (!busy(h) && !ps.claimed[h.ID] || ps.s.Now.Sub(h.PhaseAt) < ps.p.Keep)
}

func (ps *pass) holdsLargest(v *marketView, skip HostID) bool {
	if v.largest.Empty() {
		return true
	}
	for _, h := range ps.inMarket(v.m, ps.counted(v)) {
		if h.ID != skip && ps.fitsLargest(v, *h) {
			return true
		}
	}
	return slices.ContainsFunc(ps.planned, func(n plannedHost) bool {
		return n.market == v.m && n.reserve && v.fits(n.offer.Usable, n.offer.Type)
	})
}

func (ps *pass) reserves(v *marketView) {
	ps.retireInterruptedReserves(v)
	covered := ps.keepReservesCoveringTarget(v, ps.reserveOrder(v))
	var item FleetCapacity
	if !ps.holdsLargest(v, HostID{}) {
		item = v.largest
	}
	v.stoppedShort = v.holds.Stopped.Load.Minus(covered).Clamp().Upper(item)
	short := v.holds.Stopped.Load.Minus(ps.reserveSupply(v, HostID{})).Minus(ps.dueBackSupply(v)).Clamp()
	switch {
	case v.stoppedShort.Empty():
	case ps.waiting[v.m]:
		v.stoppedReason = WaitDemand
	case short.Empty() && !ps.lacksLargest(v):
		v.stoppedReason = WaitReturning
	case ps.batching():
		v.stoppedReason = WaitBatch
	case v.loaded:
		ps.buyReservesForLoad(v, short, item)
	default:
		ps.buyReservesAtFloor(v, short, item)
	}
}

func (ps *pass) retireInterruptedReserves(v *marketView) {
	for _, h := range ps.inMarket(v.m, func(h FleetHost) bool { return h.resumable() && h.Protected }) {
		ps.retireReserve(v, h, ReasonInterrupted)
	}
}

func (ps *pass) retireReserve(v *marketView, h *FleetHost, reason ActionReason) {
	v.retired[h.ID] = true
	ps.reserveRoom++
	ps.act(FleetAction{Kind: ActionRetireReserve, Reason: reason, Market: v.m, Host: new(h.ID)})
}

func (ps *pass) reserveOrder(v *marketView) []*FleetHost {
	counted := ps.counted(v)
	rebuyable := func(h *FleetHost) bool {
		_, ok := ps.typeNamed(h.InstanceType)
		return ok && !ps.cooled(*h)
	}
	candidates := ps.inMarket(v.m, func(h FleetHost) bool { return h.reserve() && !h.Protected && h.State != FleetStopping })
	slices.SortStableFunc(candidates, func(a, b *FleetHost) int {
		return cmp.Or(
			boolOrder(!counted(*a), !counted(*b)),
			boolOrder(ps.retiresForReadRegion(v, a.Region), ps.retiresForReadRegion(v, b.Region)),
			boolOrder(!ps.fitsLargest(v, *a), !ps.fitsLargest(v, *b)),
			boolOrder(!a.resumable(), !b.resumable()),
			boolOrder(rebuyable(a), rebuyable(b)),
			cmp.Compare(ps.stoppedMicros(*a), ps.stoppedMicros(*b)),
			cmp.Compare(a.Usable.CPUMillis, b.Usable.CPUMillis),
			strings.Compare(a.ID.String(), b.ID.String()))
	})
	return candidates
}

func (ps *pass) keepReservesCoveringTarget(v *marketView, ordered []*FleetHost) FleetCapacity {
	counted := ps.counted(v)
	var covered, ready FleetCapacity
	readyLargest := v.largest.Empty()
	for _, h := range ordered {
		if ready.Covers(v.holds.Stopped.Load) && readyLargest {
			ps.retireReserve(v, h, ReasonSurplus)
			continue
		}
		if counted(*h) {
			covered = covered.Plus(h.Usable)
			if h.resumable() {
				ready = ready.Plus(h.Usable)
				readyLargest = readyLargest || ps.fitsLargest(v, *h)
			}
		}
	}
	return covered
}

func (ps *pass) buyReservesForLoad(v *marketView, short, item FleetCapacity) {
	need := CoverNeed{Aggregate: short}
	if !item.Empty() {
		need = CoverNeed{Items: []CoverItem{{Shape: item, Disks: v.largestDisks, Count: 1}}, Aggregate: short.Minus(item).Clamp()}
	}
	var least FleetCapacity
	if v.m.spotCPU() {
		least = spotReserveSize(ps.p, v.holds.Stopped.Load)
	}
	result := ps.buyReserves(v, need, least, least)
	v.stoppedShort = need.Aggregate.Minus(result.Supplied).Clamp()
	if len(result.UnmetItems) > 0 {
		v.stoppedShort = short.Minus(result.Supplied).Clamp().Upper(item)
	}
	ps.reserveReason(v, item)
}

func spotReserveSize(p Policy, target FleetCapacity) FleetCapacity {
	return target.Lower(p.LargestShape.Default)
}

func (ps *pass) buyReservesAtFloor(v *marketView, short, item FleetCapacity) {
	var supplied FleetCapacity
	unmet := false
	if !item.Empty() {
		result := ps.buyReserves(v, CoverNeed{Items: []CoverItem{{Shape: item, Disks: v.largestDisks, Count: 1}}}, item, FleetCapacity{})
		for _, node := range result.Nodes {
			supplied = supplied.Plus(node.Offer.Usable)
		}
		unmet = len(result.UnmetItems) > 0
	}
	if rest := short.Minus(supplied.Upper(item)).Clamp(); !rest.Empty() {
		supplied = supplied.Plus(ps.buyReserves(v, CoverNeed{Aggregate: rest}, FleetCapacity{}, FleetCapacity{}).Supplied)
	}
	v.stoppedShort = short.Minus(supplied).Clamp()
	if unmet {
		v.stoppedShort = v.stoppedShort.Upper(item)
	}
	ps.reserveReason(v, item)
}

func (ps *pass) lacksLargest(v *marketView) bool {
	if ps.holdsLargest(v, HostID{}) {
		return false
	}
	return !slices.ContainsFunc(ps.inMarket(v.m, func(h FleetHost) bool { return ps.dueBack(v, h) }), func(h *FleetHost) bool { return ps.fitsLargest(v, *h) })
}

func (ps *pass) reserveReason(v *marketView, item FleetCapacity) {
	if v.stoppedShort.Empty() {
		return
	}
	v.stoppedReason = ps.shortReason(v.m, shapeNeed(v.m, item), true)
}

func (ps *pass) buyReserves(v *marketView, need CoverNeed, shape, least FleetCapacity) CoverResult {
	offers := ps.marketOffers(v.m, true)
	if !shape.Empty() {
		offers = preferHibernating(offers, shape, v.largestDisks)
	}
	sized := slices.DeleteFunc(slices.Clone(offers), func(o FleetOffer) bool { return !o.Usable.Covers(least) })
	if least.Empty() || len(sized) == 0 {
		return ps.coverReserves(v, need, offers)
	}
	result := ps.coverReserves(v, need, sized)
	if result.Complete(need) {
		return result
	}
	rest := ps.coverReserves(v, CoverNeed{Items: result.UnmetItems, Aggregate: need.Aggregate.Minus(result.Supplied).Clamp()}, offers)
	return CoverResult{Nodes: append(result.Nodes, rest.Nodes...), UnmetItems: rest.UnmetItems, Supplied: result.Supplied.Plus(rest.Supplied)}
}

func (ps *pass) coverReserves(v *marketView, need CoverNeed, offers []FleetOffer) CoverResult {
	result := Cover(offers, need, reserveCost(ps.p), ps.limits(min(ps.room(v.m), ps.reserveRoom, ps.hostRoom), ps.marketRanking(v.m, true)))
	for _, node := range result.Nodes {
		holds, reason := node.Offer.Usable.Lower(need.Aggregate), ReasonReserve
		for i, n := range node.Placed {
			if n > 0 {
				holds, reason = holds.Upper(need.Items[i].Shape), ReasonLargest
			}
		}
		ps.buy(v.m, node.Offer, ActionBuyReserve, reason, holds, nil, nil)
	}
	return result
}

func preferHibernating(offers []FleetOffer, shape FleetCapacity, disks int) []FleetOffer {
	fits := func(o FleetOffer) bool { return o.Usable.Covers(shape) && o.Type.DiskSlots() >= disks }
	if !slices.ContainsFunc(offers, func(o FleetOffer) bool { return o.Hibernate && fits(o) }) {
		return offers
	}
	return slices.DeleteFunc(slices.Clone(offers), func(o FleetOffer) bool { return !o.Hibernate && fits(o) })
}

func (ps *pass) rightsize(v *marketView) {
	moving := slices.ContainsFunc(ps.plan.Actions, func(a FleetAction) bool {
		return a.Market == v.m && a.Kind != ActionRetireReserve
	})
	coming := slices.ContainsFunc(v.kept, func(h *FleetHost) bool { return !serving(*h) || ps.s.Now.Sub(h.PhaseAt) < ps.p.Keep })
	steady := v.holds.Running.Load == v.want
	if ps.waiting[v.m] || ps.s.BatchWait > 0 || moving || coming || !steady || ps.room(v.m) <= 0 || ps.hostRoom <= 0 {
		return
	}
	var best *FleetOffer
	var replaced *FleetHost
	var bestPayback int64
	for _, h := range v.kept {
		if o, payback := ps.replacement(v, *h); o != nil && payback > bestPayback {
			best, replaced, bestPayback = o, h, payback
		}
	}
	if best != nil {
		ps.buy(v.m, *best, ActionRightsize, ReasonCheaper, ps.holdsOf(v, *replaced), nil, new(replaced.ID))
	}
}

func (ps *pass) holdsOf(v *marketView, h FleetHost) FleetCapacity {
	holds := v.want.Minus(v.capacity.Minus(h.Usable)).Clamp().Lower(h.Usable)
	var rooms []FleetCapacity
	for _, k := range v.kept {
		if k.ID != h.ID && serving(*k) && !ps.leaving(v, *k) {
			rooms = append(rooms, k.room())
		}
	}
	return holds.Upper(total(unplaced(rooms, v.wantParts)))
}

func (ps *pass) replacement(v *marketView, h FleetHost) (*FleetOffer, int64) {
	cost, known := ps.hostCost(h)
	refused := h.RightsizeRefusedAt != nil && ps.s.Now.Sub(*h.RightsizeRefusedAt) < ps.p.CostHorizon
	if !serving(h) || busy(h) || ps.claimed[h.ID] || h.Protected || refused || !known {
		return nil, 0
	}
	need := ps.holdsOf(v, h)
	if need.Empty() {
		return nil, 0
	}
	var best *FleetOffer
	var bestPayback int64
	provision, serving := int64(ps.p.Provision/time.Second), servingCost(ps.p)
	for _, o := range ps.marketOffers(v.m, false) {
		payback := cost - serving(o) - o.HourlyMicros*provision
		if o.Type.Name != h.InstanceType && o.Usable.Covers(need) && payback > bestPayback {
			best, bestPayback = &o, payback
		}
	}
	return best, bestPayback
}
