package billing

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

const (
	// MeteringPeriod is the UTC grid entries end on, so a running
	// container's or a stored source's usage reaches the ledger at most this
	// late, and a volume's one period later when storage has not measured
	// it since. The balance does not wait for compute: each pass writes live
	// containers' open intervals as accrued cost.
	MeteringPeriod   = 15 * time.Minute
	maxStopCommitLag = 5 * time.Minute
	// storageGone is how long a storage source's cursor outlives the source.
	storageGone = 24 * time.Hour
	// meteringWriteBatch bounds the sources one metering transaction
	// writes.
	meteringWriteBatch = 500
	cursorPruneBatch   = 5_000
	stopHostLost       = "host_lost"
	categoryImageBuild = "image-build"
	categoryDatabase   = "database"
	// buildBilledMemoryBytes is the most memory an image build bills as
	// reserved. A build reserves the memory it may use, so it never takes
	// memory a neighbour holds; that reservation places it and the
	// platform carries it. Measured use above this still bills.
	buildBilledMemoryBytes = 2 << 30

	kindContainer      = "container"
	kindVolume         = "volume"
	kindArtifacts      = "artifacts"
	kindDisk           = "disk"
	kindSeats          = "seats"
	kindDatabaseVolume = "database_volume"
	kindDatabaseBackup = "database_backup"
)

// MeterResult counts one metering pass.
type MeterResult struct {
	// Skipped means another replica held the metering lock.
	Skipped bool
	// Containers is how many containers the pass read.
	Containers int
	// Entries is how many ledger entries it offered; entries already
	// written are skipped by the database.
	Entries int
	// Failed counts sources the pass could not price; they keep their
	// cursor and are retried next pass.
	Failed int
}

type source struct {
	kind       string
	id         uuid.UUID
	owner      uuid.UUID
	workspace  *uuid.UUID
	app        *uuid.UUID
	workload   *uuid.UUID
	category   string
	imageBuild *uuid.UUID
	price      pricer
	// shape is what a container prices; storage sources leave it zero.
	shape Shape
	// expired is when credit the owner has not spent expired inside the time
	// the pass bills. Entries end there, so none holds usage from both sides
	// of an expiry.
	expired []time.Time
}

// pricer prices holding a source for d under card.
type pricer func(card RateCard, d time.Duration) (Charge, error)

// entry is one priced interval of one source.
type entry struct {
	start, end time.Time
	charge     Charge
	// billed is the container shape the entry charged, when measured use
	// exceeded the reservation; nil charges the source's shape.
	billed *Shape
}

// sourcePlan is what a pass writes for one source.
type sourcePlan struct {
	src      source
	entries  []entry
	through  time.Time
	complete bool
	accrued  int64
	advance  bool
	// held is what a source that bills in steps holds from through on.
	held *int64
}

// meteredContainer is one container a pass reads, live or recently
// stopped.
type meteredContainer struct {
	id, workspace, owner uuid.UUID
	app, workload        *uuid.UUID
	imageBuild           *uuid.UUID
	shape                Shape
	readyAt              time.Time
	stoppedAt            *time.Time
	stopReason           *string
	lastSeenAt           *time.Time
	billedThrough        *time.Time
	// replacedAt is when the first of its replacements was ready, where its
	// billing ends.
	replacedAt *time.Time
	// heldFrom is when its oldest running attempt started, which
	// preemption may yet void; preemptedFrom when the first of its attempts
	// that preemption voided started, and kept the spans of its other
	// attempts that ended after it.
	heldFrom, preemptedFrom *time.Time
	kept                    []span
	expired                 []time.Time
}

type span struct{ start, end time.Time }

// Meter advances every metered source's cursor: stopped containers get
// their last entries, live ones the entries up to their host's last report
// on the metering grid, and stored sources and seats what planStored bills.
// What containers have used and no entry holds yet is written as accrued
// cost per account. Batches commit separately, so a failure keeps the
// batches before it.
func (b *Billing) Meter(ctx context.Context) (MeterResult, error) {
	conn, err := b.session.Acquire(ctx)
	if err != nil {
		return MeterResult{}, fmt.Errorf("acquire metering connection: %w", err)
	}
	defer conn.Release()
	locked, err := New(conn).TryMeteringLock(ctx)
	if err != nil {
		return MeterResult{}, fmt.Errorf("try metering lock: %w", err)
	}
	if !locked {
		return MeterResult{Skipped: true}, nil
	}
	defer func() {
		// A failed unlock leaves the session lock held until the
		// connection closes; destroy it rather than return it to the pool.
		if err := New(conn).ReleaseMeteringLock(context.WithoutCancel(ctx)); err != nil {
			_ = conn.Conn().Close(context.WithoutCancel(ctx))
		}
	}()

	clock, err := b.queries.MeteringClock(ctx)
	if err != nil {
		return MeterResult{}, fmt.Errorf("read metering clock: %w", err)
	}
	now, measured := clock.Now, clock.MeasuredThrough
	containers, err := b.meteredContainers(ctx, stoppedLookBack(clock))
	if err != nil {
		return MeterResult{}, err
	}
	result := MeterResult{Containers: len(containers)}

	type accrual struct {
		nanos int64
		live  int
	}
	accrued := map[uuid.UUID]*accrual{}
	var batch []sourcePlan
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		if err := b.writeMetering(ctx, batch); err != nil {
			return err
		}
		for _, p := range batch {
			result.Entries += len(p.entries)
		}
		batch = batch[:0]
		return nil
	}
	add := func(p sourcePlan) error {
		if !p.advance && len(p.entries) == 0 {
			return nil
		}
		batch = append(batch, p)
		if len(batch) >= meteringWriteBatch {
			return flush()
		}
		return nil
	}
	bills := billedTime{until: now}
	for _, c := range containers {
		bills.add(c.owner, c.readyAt, c.billedThrough)
	}
	expired, err := b.lotExpiries(ctx, bills)
	if err != nil {
		return result, err
	}
	plans := make([]sourcePlan, 0, len(containers))
	for _, c := range containers {
		c.expired = expired[c.owner]
		p, err := b.planContainer(c, now, measured)
		if err != nil {
			result.Failed++
			b.logger.ErrorContext(ctx, "price container usage", "container_id", c.id, "error", err)
			continue
		}
		if live := c.stoppedAt == nil && c.replacedAt == nil; live || p.accrued > 0 {
			a := accrued[c.owner]
			if a == nil {
				a = &accrual{}
				accrued[c.owner] = a
			}
			a.nanos += p.accrued
			if live {
				a.live++
			}
		}
		plans = append(plans, p)
	}
	if err := b.chargeMeasuredUse(ctx, plans); err != nil {
		return result, err
	}
	for _, p := range plans {
		if err := add(p); err != nil {
			return result, err
		}
	}
	storage, err := b.storageSources(ctx)
	if err != nil {
		return result, err
	}
	seats, err := b.seatSources(ctx, now)
	if err != nil {
		return result, err
	}
	stored := slices.Concat(storage, seats)
	bills = billedTime{until: now}
	for _, s := range stored {
		bills.add(s.src.owner, s.from, s.cursor)
	}
	if expired, err = b.lotExpiries(ctx, bills); err != nil {
		return result, err
	}
	for _, s := range stored {
		s.src.expired = expired[s.src.owner]
		p, err := b.planStored(s, now)
		if err != nil {
			result.Failed++
			b.logger.ErrorContext(ctx, "price stored usage", "kind", s.src.kind, "source_id", s.src.id, "error", err)
			continue
		}
		if err := add(p); err != nil {
			return result, err
		}
	}
	if err := flush(); err != nil {
		return result, err
	}
	egress, err := b.meterEgress(ctx, now)
	result.Entries += egress
	if err != nil {
		return result, err
	}

	users := make([]uuid.UUID, 0, len(accrued))
	nanos := make([]int64, 0, len(accrued))
	live := make([]int32, 0, len(accrued))
	for user, a := range accrued {
		users, nanos, live = append(users, user), append(nanos, a.nanos), append(live, arith.ClampInt32(a.live))
	}
	err = pgx.BeginFunc(ctx, b.pool, func(tx pgx.Tx) error {
		q := b.queries.WithTx(tx)
		if err := ensureAccount(ctx, q, users...); err != nil {
			return err
		}
		if err := q.SetAccrued(ctx, SetAccruedParams{UserIds: users, Accrued: nanos, Live: live}); err != nil {
			return fmt.Errorf("set accrued cost: %w", err)
		}
		if err := q.RenameBilledWorkspaces(ctx); err != nil {
			return fmt.Errorf("rename billed workspaces: %w", err)
		}
		if err := q.SetStoppedSince(ctx, now); err != nil {
			return fmt.Errorf("advance metering look-back: %w", err)
		}
		if _, err := q.PruneCursors(ctx, PruneCursorsParams{
			CompleteBefore: now.Add(-2 * maxStopCommitLag), GoneBefore: now.Add(-storageGone), RowLimit: cursorPruneBatch,
		}); err != nil {
			return fmt.Errorf("prune cursors: %w", err)
		}
		return nil
	})
	if err != nil {
		return result, fmt.Errorf("finish metering pass: %w", err)
	}
	return result, nil
}

// WorkspaceBilled reports whether every use in the workspace has its ledger
// entry, so erasing the workspace's rows loses no charge.
func (b *Billing) WorkspaceBilled(ctx context.Context, workspace uuid.UUID) (bool, error) {
	clock, err := b.queries.MeteringClock(ctx)
	if err != nil {
		return false, fmt.Errorf("read metering clock: %w", err)
	}
	owes, err := b.queries.WorkspaceOwesEntries(ctx, WorkspaceOwesEntriesParams{
		WorkspaceID: workspace, Since: stoppedLookBack(clock),
	})
	if err != nil {
		return false, fmt.Errorf("read unbilled usage: %w", err)
	}
	return !owes, nil
}

// StoredSource is a kind of stored source whose row storage removes after
// it is deleted.
type StoredSource string

const (
	StoredVolume         StoredSource = kindVolume
	StoredDisk           StoredSource = kindDisk
	StoredDatabaseBackup StoredSource = kindDatabaseBackup
)

// Billed reports whether metering has written a deleted source's last
// entry, so removing its row loses no charge. Metering reads a source's
// start and end from that row, and a source no pass has seen yet is not
// billed.
func Billed(ctx context.Context, db DBTX, kind StoredSource, id uuid.UUID) (bool, error) {
	billed, err := New(db).SourceBilled(ctx, SourceBilledParams{SourceKind: string(kind), SourceID: id})
	if err != nil {
		return false, fmt.Errorf("read %s cursor: %w", kind, err)
	}
	return billed, nil
}

// billedTime is whose usage a pass bills and over what time.
type billedTime struct {
	owners       []uuid.UUID
	since, until time.Time
}

// add counts a source of owner billed from start, or from where its cursor
// stands.
func (b *billedTime) add(owner uuid.UUID, start time.Time, cursor *time.Time) {
	from := pick.Later(start, pick.Value(cursor))
	if len(b.owners) == 0 || from.Before(b.since) {
		b.since = from
	}
	b.owners = append(b.owners, owner)
}

func (b *Billing) lotExpiries(ctx context.Context, bills billedTime) (map[uuid.UUID][]time.Time, error) {
	if len(bills.owners) == 0 {
		return nil, nil
	}
	rows, err := b.queries.LotExpiries(ctx, LotExpiriesParams{Owners: bills.owners, Since: bills.since, Until: bills.until})
	if err != nil {
		return nil, fmt.Errorf("read credit expiries: %w", err)
	}
	out := map[uuid.UUID][]time.Time{}
	for _, r := range rows {
		out[r.UserID] = append(out[r.UserID], r.ExpiresAt)
	}
	return out, nil
}

func stoppedLookBack(clock MeteringClockRow) time.Time {
	return pick.Earlier(clock.StoppedSince, clock.MeasuredThrough).Add(-maxStopCommitLag)
}

func (b *Billing) meteredContainers(ctx context.Context, since time.Time) ([]meteredContainer, error) {
	rows, err := b.queries.MeteredContainers(ctx, since)
	if err != nil {
		return nil, fmt.Errorf("read metered containers: %w", err)
	}
	out := make([]meteredContainer, 0, len(rows))
	for _, r := range rows {
		out = append(out, meteredContainer{
			id: r.ID, workspace: r.WorkspaceID, owner: r.OwnerID, app: r.AppID, workload: r.WorkloadID,
			imageBuild: r.ImageBuildID, readyAt: r.ReadyAt, stoppedAt: r.StoppedAt, stopReason: r.StopReason,
			lastSeenAt: r.LastSeenAt, billedThrough: r.BilledThrough, replacedAt: r.ReplacedAt, heldFrom: r.HeldFrom,
			preemptedFrom: r.PreemptedFrom, kept: spans(r.KeptStarts, r.KeptEnds),
			shape: Shape{
				Owner: BillingOwner(r.BillingOwner), Class: RateClass(r.RateClass), GPU: GPUType(r.GpuType),
				GPUCount: int(r.GpuCount), CPUMillis: r.CpuMillis, MemoryBytes: r.MemoryBytes,
			},
		})
	}
	return out, nil
}

// planContainer decides one container's entries, its new cursor and its
// accrued cost at now. A container is billed from ready to stopped; one on a
// lost host ends at the host's last report, and a live one is never billed
// past it. One a replacement took over from ends once the replacement was
// ready, so the two never bill the same instant. An attempt that ends by
// preemption bills nothing: from the first such attempt's start a
// container bills only the time its other attempts ran, and since any
// running attempt may be preempted, no entry is written past the start of
// one until it ends. Entries price measured use, so a period is written
// only once its use is complete at measured, observability's watermark;
// until then it is accrued. A build reserves at most
// buildBilledMemoryBytes as billing sees it.
func (b *Billing) planContainer(c meteredContainer, now, measured time.Time) (sourcePlan, error) {
	shape, category := c.shape, ""
	if c.imageBuild != nil {
		shape.MemoryBytes, category = min(shape.MemoryBytes, buildBilledMemoryBytes), categoryImageBuild
	}
	src := source{
		kind: kindContainer, id: c.id, owner: c.owner, workspace: &c.workspace, app: c.app, workload: c.workload, shape: shape, expired: c.expired,
		category: category, imageBuild: c.imageBuild, price: func(card RateCard, d time.Duration) (Charge, error) { return card.price(shape, d) },
	}
	start := c.readyAt
	if c.billedThrough != nil && c.billedThrough.After(start) {
		start = *c.billedThrough
	}
	end, ended := start, false
	switch {
	case c.stoppedAt != nil:
		end, ended = *c.stoppedAt, true
		if c.stopReason != nil && *c.stopReason == stopHostLost && c.lastSeenAt != nil && c.lastSeenAt.Before(end) {
			end = *c.lastSeenAt
		}
	case c.lastSeenAt != nil:
		end = pick.Later(start, pick.Earlier(now, *c.lastSeenAt))
	}
	if c.replacedAt != nil && !c.replacedAt.After(end) {
		end, ended = *c.replacedAt, true
	}
	if c.heldFrom != nil {
		measured = pick.Earlier(measured, *c.heldFrom)
	}
	billed := billedSpans(start, end, c.preemptedFrom, c.kept)
	if ended && !measured.Before(end) {
		entries, err := b.spanEntries(src, billed)
		if err != nil {
			return sourcePlan{}, err
		}
		return sourcePlan{src: src, entries: entries, through: pick.Later(start, end), complete: true, advance: true}, nil
	}
	return b.planOpen(src, start, end, billed, measured)
}

func (b *Billing) spanEntries(src source, spans []span) ([]entry, error) {
	var out []entry
	for _, s := range spans {
		e, err := b.entries(src, s.start, s.end)
		if err != nil {
			return nil, err
		}
		out = append(out, e...)
	}
	return out, nil
}

// billedSpans are what a container bills of [start, end): all of it before
// preempted, when the first of its attempts that preemption ended started,
// and after that the spans its other attempts ran, kept, in start order.
func billedSpans(start, end time.Time, preempted *time.Time, kept []span) []span {
	if preempted == nil {
		return []span{{start, end}}
	}
	out := []span{{start, pick.Later(start, pick.Earlier(*preempted, end))}}
	for _, k := range kept {
		last := &out[len(out)-1]
		k = span{pick.Later(k.start, last.start), pick.Earlier(k.end, end)}
		switch {
		case !k.start.Before(k.end):
		case !k.start.After(last.end):
			last.end = pick.Later(last.end, k.end)
		default:
			out = append(out, k)
		}
	}
	return slices.DeleteFunc(out, func(s span) bool { return !s.start.Before(s.end) })
}

func spans(starts, ends []time.Time) []span {
	out := make([]span, len(starts))
	for n := range starts {
		out[n] = span{starts[n], ends[n]}
	}
	return out
}

// planOpen writes what billed holds of the periods of [start, horizon)
// whose use is complete at measured and accrues the rest.
func (b *Billing) planOpen(src source, start, horizon time.Time, billed []span, measured time.Time) (sourcePlan, error) {
	closed := pick.Earlier(horizon, measured).Truncate(MeteringPeriod)
	var written, open []span
	for _, s := range billed {
		if closed.After(s.start) {
			written = append(written, span{s.start, pick.Earlier(s.end, closed)})
		}
		if s.end.After(closed) {
			open = append(open, span{pick.Later(s.start, closed), s.end})
		}
	}
	plan := sourcePlan{src: src, through: start}
	if closed.After(start) {
		entries, err := b.spanEntries(src, written)
		if err != nil {
			return sourcePlan{}, err
		}
		plan.entries, plan.through, plan.advance = entries, closed, true
	}
	accrued, err := b.spanEntries(src, open)
	if err != nil {
		return sourcePlan{}, err
	}
	for _, e := range accrued {
		plan.accrued += e.charge.Total()
	}
	return plan, nil
}

// storedSource is a stored source or an account's seats, with where its
// billing starts and ends. Storage keeps a deleted source's row until Billed
// reports its last entry written, so no end is lost.
type storedSource struct {
	src         source
	from        time.Time
	cursor      *time.Time
	billingEnds *time.Time
	// sizedAt is when the size src prices was measured, for a size that is
	// not recorded as it changes; nil is the pass's own instant.
	sizedAt *time.Time
	// held is the amount a source bills in steps. record says its cursor
	// does not hold that amount, and was prices the source at the amount
	// the cursor does hold.
	held   *int64
	record bool
	was    pricer
}

// stepped makes s a source that holds held now, priced by price. A cursor
// that does not say what it held is taken to have held the same.
func (s storedSource) stepped(held int64, atCursor *int64, price func(held int64) pricer) storedSource {
	s.src.price, s.held = price(held), &held
	s.record = atCursor == nil || *atCursor != held
	if atCursor != nil && s.record {
		s.was = price(*atCursor)
	}
	return s
}

// storageSources reads every volume, disk, app's artifacts, database volume
// and database backup with their size now. Artifacts and a disk's stored
// bytes are recorded exactly and sampled when a quarter-hour closes; a
// volume is measured by storage's sweep. A disk's declared size bills while
// a container holds it, and a database volume its provisioned size at that
// rate whether or not one does. A source whose owner is in an unfunded
// retention period stores free.
func (b *Billing) storageSources(ctx context.Context) ([]storedSource, error) {
	var out []storedSource
	volumes, err := b.queries.MeteredVolumes(ctx)
	if err != nil {
		return nil, fmt.Errorf("read volumes: %w", err)
	}
	for _, v := range volumes {
		out = append(out, storedSource{
			src: source{kind: kindVolume, id: v.ID, owner: v.OwnerID, workspace: &v.WorkspaceID, category: kindVolume,
				price: volumePrice(v.SizeBytes, v.Waived)},
			from: v.CreatedAt, cursor: v.BilledThrough, billingEnds: v.BillingEndsAt, sizedAt: &v.MeasuredAt,
		})
	}
	artifacts, err := b.queries.MeteredArtifacts(ctx)
	if err != nil {
		return nil, fmt.Errorf("read artifacts: %w", err)
	}
	for _, a := range artifacts {
		out = append(out, storedSource{
			src: source{kind: kindArtifacts, id: a.SourceID, owner: a.OwnerID, workspace: &a.WorkspaceID, app: a.AppID,
				category: kindArtifacts, price: volumePrice(a.StoredBytes, a.Waived)},
			from: a.FirstStoredAt, cursor: a.BilledThrough, billingEnds: a.BillingEndsAt,
		})
	}
	disks, err := b.queries.MeteredDisks(ctx)
	if err != nil {
		return nil, fmt.Errorf("read disks: %w", err)
	}
	for _, d := range disks {
		out = append(out, storedSource{
			src:  source{kind: kindDisk, id: d.ID, owner: d.OwnerID, workspace: &d.WorkspaceID, category: kindDisk},
			from: d.CreatedAt, cursor: d.BilledThrough, billingEnds: d.BillingEndsAt,
		}.stepped(d.AttachedBytes, d.Held, func(attached int64) pricer {
			return diskPrice(Charge{StoredBytes: d.StoredBytes, AttachedBytes: attached}, d.Waived)
		}))
	}
	databases, err := b.queries.MeteredDatabaseStorage(ctx, databaseBackupDisksIncluded)
	if err != nil {
		return nil, fmt.Errorf("read database storage: %w", err)
	}
	for _, d := range databases {
		s := storedSource{
			src:  source{kind: d.Kind, id: d.ID, owner: d.OwnerID, workspace: &d.WorkspaceID, app: d.AppID, workload: d.WorkloadID},
			from: d.BilledFrom, cursor: d.BilledThrough, billingEnds: d.BillingEndsAt,
		}
		switch d.Kind {
		case kindDatabaseBackup:
			s.src.price = volumePrice(d.Bytes, d.Waived)
		case kindDatabaseVolume:
			s = s.stepped(d.Bytes, d.Held, func(bytes int64) pricer {
				return func(card RateCard, dur time.Duration) (Charge, error) {
					if card.Disk == nil {
						return Charge{}, errors.New("no disk rate was published then")
					}
					c := Charge{Version: card.Version, StoredBytes: bytes}
					if !d.Waived {
						c.StorageNanos = storageCost(card.Disk.AttachedGiBMonth, bytes, dur)
					}
					return c, nil
				}
			})
		default:
			return nil, fmt.Errorf("database storage %s has unknown kind %q", d.ID, d.Kind)
		}
		out = append(out, s)
	}
	return out, nil
}

func volumePrice(bytes int64, waived bool) pricer {
	return func(card RateCard, d time.Duration) (Charge, error) {
		c := Charge{Version: card.Version, StoredBytes: bytes}
		if !waived {
			c.StorageNanos = storageCost(card.Platform.VolumeGiBMonth, bytes, d)
		}
		return c, nil
	}
}

// diskPrice prices the bytes a disk holds and its declared size while
// attached.
func diskPrice(holds Charge, waived bool) pricer {
	return func(card RateCard, d time.Duration) (Charge, error) {
		if card.Disk == nil {
			return Charge{}, errors.New("no disk rate was published then")
		}
		c := holds
		c.Version = card.Version
		if !waived {
			c.StorageNanos = storageCost(card.Disk.StoredGiBMonth, c.StoredBytes, d)
			c.AttachedNanos = storageCost(card.Disk.AttachedGiBMonth, c.AttachedBytes, d)
		}
		return c, nil
	}
}

// seatSources reads the seats of every account that holds some now, or
// whose cursor says it held some or does not say. Seats start at the pass
// that first sees them.
func (b *Billing) seatSources(ctx context.Context, now time.Time) ([]storedSource, error) {
	least := slices.MinFunc(Plans(), func(a, b Plan) int { return a.Entitlements.MaxMembers - b.Entitlements.MaxMembers })
	rows, err := b.queries.MeteredSeats(ctx, arith.ClampInt32(least.Entitlements.MaxMembers))
	if err != nil {
		return nil, fmt.Errorf("read members: %w", err)
	}
	var out []storedSource
	for _, r := range rows {
		plan, err := planOfTerms(TermsVersion(r.TermsVersion))
		if err != nil {
			return nil, err
		}
		e, err := accountEntitlements(plan, true, r.Complimentary)
		if err != nil {
			return nil, err
		}
		var seats int64
		if e.ExtraMembers {
			seats = max(0, int64(r.Members)-int64(e.MaxMembers))
		}
		from := now
		switch {
		case r.BilledThrough != nil && pick.Or(r.Held, seats) > 0:
			from = *r.BilledThrough
		case seats == 0 && (r.BilledThrough == nil || r.Held != nil):
			continue
		}
		out = append(out, storedSource{
			src:  source{kind: kindSeats, id: r.UserID, owner: r.UserID, category: kindSeats},
			from: from, cursor: r.BilledThrough,
		}.stepped(seats, r.Held, seatPrice))
	}
	return out, nil
}

func seatPrice(seats int64) pricer {
	return func(card RateCard, d time.Duration) (Charge, error) {
		return Charge{Version: card.Version, Seats: int(seats), SeatNanos: seatCost(card.Platform.SeatMonth, int(seats), d)}, nil
	}
}

// planStored bills s from its start, or where its cursor stands, to the
// last quarter-hour that closed, or to its end. A quarter-hour whose size
// was measured before it closed waits one more for a later measurement and
// then bills at the size last measured, so a source storage cannot measure
// is still billed. When what s holds changed since its cursor, the time up
// to this pass bills at what it held before. A pass writes the cursor of a
// source that has none or whose cursor does not hold what it holds now.
func (b *Billing) planStored(s storedSource, now time.Time) (sourcePlan, error) {
	start := s.from
	if s.cursor != nil && s.cursor.After(start) {
		start = *s.cursor
	}
	end, stepped, complete := now.Truncate(MeteringPeriod), now, false
	if s.sizedAt != nil {
		end = pick.Later(s.sizedAt.Truncate(MeteringPeriod), end.Add(-MeteringPeriod))
	}
	if s.billingEnds != nil {
		end, stepped, complete = *s.billingEnds, *s.billingEnds, true
	}
	plan := sourcePlan{src: s.src, complete: complete, held: s.held, advance: s.cursor == nil || complete || s.record}
	bill := func(price pricer, to time.Time) error {
		if price == nil || !to.After(start) {
			return nil
		}
		src := s.src
		src.price = price
		entries, err := b.entries(src, start, to)
		if err != nil {
			return err
		}
		plan.entries, plan.advance, start = append(plan.entries, entries...), true, to
		return nil
	}
	if err := bill(s.was, stepped); err != nil {
		return sourcePlan{}, err
	}
	if err := bill(s.src.price, end); err != nil {
		return sourcePlan{}, err
	}
	plan.through = start
	return plan, nil
}

// entries prices [start, end) of src in pieces that end on the metering
// grid, on published rate changes and where the owner's credit expired.
func (b *Billing) entries(src source, start, end time.Time) ([]entry, error) {
	var out []entry
	cuts := slices.Concat(b.rates.changesBetween(start, end), src.expired)
	slices.SortFunc(cuts, time.Time.Compare)
	for from := start; from.Before(end); {
		to := pick.Earlier(from.Truncate(MeteringPeriod).Add(MeteringPeriod), end)
		for len(cuts) > 0 && !cuts[0].After(from) {
			cuts = cuts[1:]
		}
		if len(cuts) > 0 && cuts[0].Before(to) {
			to = cuts[0]
		}
		card, err := b.rates.cardAt(from)
		if err != nil {
			return nil, err
		}
		charge, err := src.price(card, to.Sub(from))
		if err != nil {
			return nil, err
		}
		out = append(out, entry{start: from, end: to, charge: charge})
		from = to
	}
	return out, nil
}

// writeMetering commits one batch: accounts for every owner, the entries
// with their hourly totals, and the cursors.
func (b *Billing) writeMetering(ctx context.Context, batch []sourcePlan) error {
	users, p, cursors := ledgerParams(batch)
	err := pgx.BeginFunc(ctx, b.pool, func(tx pgx.Tx) error {
		return writeLedger(ctx, b.queries.WithTx(tx), users, p, cursors)
	})
	if err != nil {
		return fmt.Errorf("write metering batch: %w", err)
	}
	return nil
}

// ledgerParams lays a batch out as the columns the insert takes.
func ledgerParams(batch []sourcePlan) ([]uuid.UUID, InsertLedgerEntriesParams, AdvanceCursorsParams) {
	var p InsertLedgerEntriesParams
	var cursors AdvanceCursorsParams
	owners := map[uuid.UUID]bool{}
	for _, plan := range batch {
		src := plan.src
		owners[src.owner] = true
		for _, e := range plan.entries {
			p.SourceKinds = append(p.SourceKinds, src.kind)
			p.SourceIds = append(p.SourceIds, src.id)
			p.StartedAts = append(p.StartedAts, e.start)
			p.EndedAts = append(p.EndedAts, e.end)
			p.UserIds = append(p.UserIds, src.owner)
			p.WorkspaceIds = append(p.WorkspaceIds, orNil(src.workspace))
			p.AppIds = append(p.AppIds, orNil(src.app))
			p.WorkloadIds = append(p.WorkloadIds, orNil(src.workload))
			p.Categories = append(p.Categories, src.category)
			p.ImageBuildIds = append(p.ImageBuildIds, orNil(src.imageBuild))
			shape := src.shape
			if e.billed != nil {
				shape = *e.billed
			}
			owner, class := shape.Owner, shape.Class
			if owner == "" {
				owner, class = OwnerPlatformFleet, ClassAuto
			}
			p.BillingOwners = append(p.BillingOwners, string(owner))
			p.RateClasses = append(p.RateClasses, string(class))
			p.GpuTypes = append(p.GpuTypes, string(shape.GPU))
			p.GpuCounts = append(p.GpuCounts, arith.ClampInt32(shape.GPUCount))
			p.CpuMillis = append(p.CpuMillis, int64(shape.CPUMillis))
			p.MemoryBytes = append(p.MemoryBytes, shape.MemoryBytes)
			p.PricingVersions = append(p.PricingVersions, e.charge.Version)
			p.ContainerNanos = append(p.ContainerNanos, e.charge.ContainerNanos)
			p.CpuNanos = append(p.CpuNanos, e.charge.CPUNanos)
			p.MemoryNanos = append(p.MemoryNanos, e.charge.MemoryNanos)
			p.GpuNanos = append(p.GpuNanos, e.charge.GPUNanos)
			p.StoredBytes = append(p.StoredBytes, e.charge.StoredBytes)
			p.AttachedBytes = append(p.AttachedBytes, e.charge.AttachedBytes)
			p.StorageNanos = append(p.StorageNanos, e.charge.StorageNanos)
			p.AttachedNanos = append(p.AttachedNanos, e.charge.AttachedNanos)
			p.EgressBytes = append(p.EgressBytes, e.charge.EgressBytes)
			p.EgressNanos = append(p.EgressNanos, e.charge.EgressNanos)
			p.Seats = append(p.Seats, arith.ClampInt32(e.charge.Seats))
			p.SeatNanos = append(p.SeatNanos, e.charge.SeatNanos)
		}
		if plan.advance {
			cursors.Kinds = append(cursors.Kinds, src.kind)
			cursors.Ids = append(cursors.Ids, src.id)
			cursors.Through = append(cursors.Through, plan.through)
			cursors.Complete = append(cursors.Complete, plan.complete)
			cursors.Stepped = append(cursors.Stepped, plan.held != nil)
			cursors.Held = append(cursors.Held, pick.Value(plan.held))
		}
	}
	users := make([]uuid.UUID, 0, len(owners))
	for user := range owners {
		users = append(users, user)
	}
	return users, p, cursors
}

// writeLedger writes entries and cursors in the caller's transaction,
// creating the accounts they charge first.
func writeLedger(ctx context.Context, q *Queries, users []uuid.UUID, p InsertLedgerEntriesParams, cursors AdvanceCursorsParams) error {
	if err := ensureAccount(ctx, q, users...); err != nil {
		return err
	}
	if len(p.SourceIds) > 0 {
		if err := q.InsertLedgerEntries(ctx, p); err != nil {
			return fmt.Errorf("insert ledger entries: %w", err)
		}
	}
	if len(cursors.Ids) > 0 {
		if err := q.AdvanceCursors(ctx, cursors); err != nil {
			return fmt.Errorf("advance cursors: %w", err)
		}
	}
	return nil
}

type Egress struct {
	Workspace uuid.UUID
	App       *uuid.UUID
	Workload  *uuid.UUID
	Bytes     int64
	At        time.Time
}

const egressLag = 5 * time.Minute

func RecordEgress(ctx context.Context, db DBTX, e Egress) error {
	if e.Bytes <= 0 {
		return nil
	}
	err := New(db).RecordEgress(ctx, RecordEgressParams{
		WorkspaceID: e.Workspace, AppID: orNil(e.App), WorkloadID: orNil(e.Workload),
		Quarter: e.At.UTC().Truncate(MeteringPeriod), Bytes: e.Bytes,
	})
	if err != nil {
		return fmt.Errorf("record egress: %w", err)
	}
	return nil
}

// meterEgress prices every closed quarter of egress into the ledger and
// removes it, one batch per transaction.
func (b *Billing) meterEgress(ctx context.Context, now time.Time) (int, error) {
	written := 0
	for {
		n, err := b.meterEgressBatch(ctx, now)
		written += n
		if err != nil || n < meteringWriteBatch {
			return written, err
		}
	}
}

func (b *Billing) meterEgressBatch(ctx context.Context, now time.Time) (int, error) {
	n := 0
	err := pgx.BeginFunc(ctx, b.pool, func(tx pgx.Tx) error {
		q := b.queries.WithTx(tx)
		rows, err := q.ClosedEgress(ctx, ClosedEgressParams{Before: now.Add(-egressLag - MeteringPeriod), RowLimit: meteringWriteBatch})
		if err != nil {
			return fmt.Errorf("read closed egress: %w", err)
		}
		n = len(rows)
		if n == 0 {
			return nil
		}
		var batch []sourcePlan
		var del DeleteEgressParams
		for _, r := range rows {
			card, err := b.rates.cardAt(r.Quarter)
			if err != nil {
				return err
			}
			src := source{kind: "egress", id: r.WorkspaceID, owner: r.OwnerID, workspace: &r.WorkspaceID}
			if r.AppID != uuid.Nil {
				app := r.AppID
				src.app, src.id = &app, app
			}
			if r.WorkloadID != uuid.Nil {
				workload := r.WorkloadID
				src.workload, src.id = &workload, workload
			}
			charge := Charge{Version: card.Version, EgressBytes: r.Bytes, EgressNanos: costOver(card.Platform.EgressGiB, r.Bytes, bytesPerGiB, 1, 1)}
			batch = append(batch, sourcePlan{src: src, entries: []entry{{start: r.Quarter, end: r.Quarter.Add(MeteringPeriod), charge: charge}}})
			del.WorkspaceIds = append(del.WorkspaceIds, r.WorkspaceID)
			del.AppIds = append(del.AppIds, r.AppID)
			del.WorkloadIds = append(del.WorkloadIds, r.WorkloadID)
			del.Quarters = append(del.Quarters, r.Quarter)
		}
		users, entries, cursors := ledgerParams(batch)
		if err := writeLedger(ctx, q, users, entries, cursors); err != nil {
			return err
		}
		if err := q.DeleteEgress(ctx, del); err != nil {
			return fmt.Errorf("delete priced egress: %w", err)
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("meter egress: %w", err)
	}
	return n, nil
}

func orNil(id *uuid.UUID) uuid.UUID {
	if id == nil {
		return uuid.Nil
	}
	return *id
}
