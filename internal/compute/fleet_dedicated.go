package compute

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/database"
)

const dedicatedIdle = 5 * time.Minute

const (
	launchBackoff    = time.Minute
	launchBackoffMax = 30 * time.Minute
	launchMemory     = 6 * time.Hour
)

type launchFailures struct {
	count int
	last  time.Time
}

func (f launchFailures) retryAt() time.Time {
	if f.count == 0 {
		return time.Time{}
	}
	return f.last.Add(min(launchBackoffMax, launchBackoff<<min(f.count-1, 16)))
}

// DatabaseHostFailure is why a database's latest host failed before it ran
// anything, and when the planner buys the next one.
type DatabaseHostFailure struct {
	Failure  Failure
	Message  string
	FailedAt time.Time
	RetryAt  time.Time
}

// ExchangeDatabaseHosts runs in the transaction that exchanges what database
// nodes a and b run. hosts_database is a unique index, which Postgres checks
// row by row, so a's hosts name no database while b's move.
func ExchangeDatabaseHosts(ctx context.Context, tx pgx.Tx, a, b uuid.UUID) error {
	q := New(tx)
	held, err := q.DetachDatabaseHosts(ctx, &a)
	if err != nil {
		return fmt.Errorf("detach the hosts of database %s: %w", a, err)
	}
	if err := q.MoveDatabaseHosts(ctx, MoveDatabaseHostsParams{FromDatabaseID: b, ToDatabaseID: a}); err != nil {
		return fmt.Errorf("move the hosts of database %s: %w", b, err)
	}
	if err := q.AttachDatabaseHosts(ctx, AttachDatabaseHostsParams{DatabaseID: b, Ids: held}); err != nil {
		return fmt.Errorf("attach hosts to database %s: %w", b, err)
	}
	return database.Notify(ctx, tx, ChannelCompute, a.String())
}

// DatabaseHostFailures reads, by database, the failure each database's
// start waits on; a database whose hosts are not failing is absent.
func DatabaseHostFailures(ctx context.Context, db DBTX, databases []uuid.UUID) (map[uuid.UUID]DatabaseHostFailure, error) {
	out := map[uuid.UUID]DatabaseHostFailure{}
	if len(databases) == 0 {
		return out, nil
	}
	rows, err := New(db).DatabaseLaunchFailures(ctx, DatabaseLaunchFailuresParams{DatabaseIds: databases, WindowSeconds: launchMemory.Seconds()})
	if err != nil {
		return nil, fmt.Errorf("read database host failures: %w", err)
	}
	for _, f := range rows {
		out[f.DatabaseID] = DatabaseHostFailure{
			Failure: Failure(f.Failure), Message: f.Message, FailedAt: f.FailedAt,
			RetryAt: launchFailures{count: int(f.Failures), last: f.FailedAt}.retryAt(),
		}
	}
	return out, nil
}

type dedicatedLimits struct {
	maxHosts     int
	placeWithin  time.Duration
	blockVolumes bool
	failures     map[uuid.UUID]launchFailures
}

type databaseDemand struct {
	connection *uuid.UUID
	container  uuid.UUID
	database   uuid.UUID
	size       string
	since      time.Time
	region     string
	at         databasePlace
}

type databasePlace struct {
	region, zone, avoidZone string
}

func (at databasePlace) admits(region, zone, zoneID string) bool {
	return (at.region == "" || at.region == region) && (at.zone == "" || at.zone == zone || at.zone == zoneID) &&
		(at.avoidZone == "" || (at.avoidZone != zone && at.avoidZone != zoneID))
}

type boundHost struct {
	id           uuid.UUID
	database     uuid.UUID
	instanceType string
	region       string
	zone, zoneID string
	phase        Phase
	serving      bool
	containers   int
	idleSince    time.Time
	size         string
	place        databasePlace
}

func (h boundHost) serves(size string, at databasePlace) bool {
	s, sold := DatabaseSizeNamed(size)
	return sold && s.InstanceType == h.instanceType && at.admits(h.region, h.zone, h.zoneID)
}

type dedicatedBuy struct {
	host, database uuid.UUID
	offer          FleetOffer
}

type dedicatedPlan struct {
	buys                      []dedicatedBuy
	drains, cancels, unplaced []uuid.UUID
	waits                     []ContainerWait
}

func planDedicated(p Policy, now time.Time, hosts []boundHost, pending []databaseDemand, in OfferInputs, limits dedicatedLimits) (dedicatedPlan, error) {
	var plan dedicatedPlan
	wanted := map[uuid.UUID]databaseDemand{}
	for _, d := range pending {
		if first, seen := wanted[d.database]; !seen || d.since.Before(first.since) {
			wanted[d.database] = d
		}
	}
	kept := map[uuid.UUID]boundHost{}
	leaving := map[uuid.UUID]bool{}
	for _, h := range hosts {
		size, at := h.size, h.place
		d, waited := wanted[h.database]
		if waited {
			size, at = d.size, d.at
		}
		suits := h.serves(size, at)
		switch {
		case h.containers > 0:
			kept[h.database] = h
		case waited && suits && h.serving && now.Sub(latest(h.idleSince, d.since)) >= limits.placeWithin:
			plan.unplaced, leaving[h.database] = append(plan.unplaced, h.id), true
		case waited && suits:
			kept[h.database] = h
		case h.phase == PhaseRequested:
			plan.cancels, leaving[h.database] = append(plan.cancels, h.id), true
		case h.phase != PhaseReady:
			kept[h.database] = h
		case !suits || now.Sub(h.idleSince) >= dedicatedIdle:
			plan.drains, leaving[h.database] = append(plan.drains, h.id), true
		default:
			kept[h.database] = h
		}
	}
	in.QuotaUsed = maps.Clone(in.QuotaUsed)
	if in.QuotaUsed == nil {
		in.QuotaUsed = map[QuotaKey]int64{}
	}
	bought := map[uuid.UUID]uuid.UUID{}
	for _, d := range pending {
		w := ContainerWait{Container: d.container}
		h, live := kept[d.database]
		switch {
		case live && h.serves(d.size, d.at):
			w.Host = new(HostID(h.id))
			if !h.serving {
				w.Wait = new(WaitProvisioning)
			}
		case live || leaving[d.database]:
			w.Wait = new(WaitDeferred)
		case bought[d.database] != uuid.Nil:
			w.Wait, w.Host = new(WaitProvisioning), new(HostID(bought[d.database]))
		case !limits.blockVolumes:
			w.Wait = new(WaitNoOffer)
		case now.Before(limits.failures[d.database].retryAt()):
			w.Wait = new(WaitCooldown)
		case len(kept)+len(plan.buys) >= limits.maxHosts:
			w.Wait = new(WaitLimit)
		default:
			offer, wait := dedicatedOffer(p, d, in)
			if wait != WaitNone {
				w.Wait = new(wait)
				break
			}
			id, err := uuid.NewV7()
			if err != nil {
				return dedicatedPlan{}, fmt.Errorf("name a host: %w", err)
			}
			in.QuotaUsed[offer.Quota] += offer.Type.VCPUs()
			plan.buys, bought[d.database] = append(plan.buys, dedicatedBuy{host: id, database: d.database, offer: offer}), id
			w.Wait, w.Host = new(WaitProvisioning), new(HostID(id))
		}
		plan.waits = append(plan.waits, w)
	}
	return plan, nil
}

func latest(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func dedicatedOffer(p Policy, d databaseDemand, in OfferInputs) (FleetOffer, CapacityWait) {
	size, sold := DatabaseSizeNamed(d.size)
	if !sold {
		return FleetOffer{}, WaitNoOffer
	}
	in.Catalog = slices.DeleteFunc(slices.Clone(in.Catalog), func(t CatalogType) bool { return t.Name != size.InstanceType })
	in.OwnerPays = true
	if d.at.region != "" {
		network, served := in.Networks[d.at.region]
		if !served {
			return FleetOffer{}, WaitNoOffer
		}
		in.Networks = map[string]Network{d.at.region: network}
	}
	need := Requirement{Region: d.region, Zone: d.at.zone}
	ranked := func(in OfferInputs) []FleetOffer {
		return slices.DeleteFunc(RankOffers(p, need, false, in), func(o FleetOffer) bool { return !d.at.admits(o.Region, o.Zone, o.ZoneID) })
	}
	if offers := ranked(in); len(offers) > 0 {
		return offers[0], WaitNone
	}
	offered := func(relax func(*OfferInputs)) bool {
		relaxed := in
		relax(&relaxed)
		return len(ranked(relaxed)) > 0
	}
	switch {
	case offered(func(in *OfferInputs) { in.Cooldowns = nil }):
		return FleetOffer{}, WaitCooldown
	case offered(func(in *OfferInputs) { in.Quotas = nil }):
		return FleetOffer{}, WaitQuota
	}
	return FleetOffer{}, WaitNoOffer
}

func (ps *fleetPass) dedicated(a account, rows []PlannerHostsRow, pending []databaseDemand, in OfferInputs, others []FleetHost) (map[QuotaKey]int64, error) {
	held := make([]FleetHost, 0, len(rows))
	var hosts []boundHost
	for _, row := range rows {
		h := fleetHostOf(row, ps.r.now)
		held = append(held, h)
		target, live := ps.r.targets[row.ID]
		if !live {
			continue
		}
		hosts = append(hosts, boundHost{
			id: row.ID, database: *row.DatabaseID, instanceType: row.InstanceType,
			region: row.Region, zone: row.AvailabilityZone, zoneID: row.AvailabilityZoneID,
			phase: Phase(row.Phase), serving: h.State == FleetServing, containers: int(row.Containers), idleSince: target.IdleSince,
			size: target.Size, place: databasePlace{region: target.Region, zone: target.Zone, avoidZone: target.AvoidZone},
		})
	}
	used := QuotaUse(held, in.Catalog)
	in.QuotaUsed = QuotaUse(slices.Concat(others, held), in.Catalog)
	plan, err := planDedicated(ps.p, ps.r.now, hosts, pending, in, dedicatedLimits{
		maxHosts: ps.c.fleet.MaxDatabaseHosts, placeWithin: ps.c.fleet.DatabasePlaceTimeout, blockVolumes: a.blockVolumes, failures: ps.r.launchFailures,
	})
	if err != nil {
		return nil, err
	}
	for _, b := range plan.buys {
		h := requested(b.host, a, b.offer, FleetAction{Kind: ActionBuy, Reason: ReasonWork})
		h.DatabaseID = &b.database
		ps.w.buys, ps.reasons[b.host] = append(ps.w.buys, h), ReasonWork
		used[b.offer.Quota] += b.offer.Type.VCPUs()
	}
	for _, id := range plan.cancels {
		ps.w.retires, ps.reasons[id] = append(ps.w.retires, id), ReasonUnclaimed
	}
	ps.w.unneeded = append(ps.w.unneeded, plan.drains...)
	ps.w.unplaced = append(ps.w.unplaced, plan.unplaced...)
	ps.settleWaits(FleetPlan{Waits: plan.waits}, nil)
	return used, nil
}

func quotasLess(quotas []VCPUQuota, used map[QuotaKey]int64) []VCPUQuota {
	out := slices.Clone(quotas)
	for i := range out {
		out[i].VCPUs -= used[out[i].Key]
	}
	return out
}
