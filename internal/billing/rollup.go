package billing

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/pick"
)

// rollupBatch bounds the accounts one rollup pass settles; each settles in
// its own transaction.
const rollupBatch = 200

const (
	kindSubscription = "subscription"
	kindPurchased    = "purchased"
)

// RollupResult counts one rollup pass.
type RollupResult struct {
	Accounts int
	// More means the pass stopped at its batch bound with accounts still
	// due.
	More bool
}

// Rollup settles due accounts: it covers their uncovered hours from credit,
// oldest hour first, and writes each balance and month's spend. An account
// fails alone and stays due.
func (b *Billing) Rollup(ctx context.Context) (RollupResult, error) {
	var result RollupResult
	for result.Accounts < rollupBatch {
		settled, err := b.rollupOne(ctx, nil)
		if err != nil {
			return result, err
		}
		if !settled {
			return result, nil
		}
		result.Accounts++
	}
	result.More = true
	return result, nil
}

// rollupOne settles the account user, or claims the next due account when
// user is nil. It reports whether it settled one.
func (b *Billing) rollupOne(ctx context.Context, user *uuid.UUID) (bool, error) {
	settled := false
	err := pgx.BeginFunc(ctx, b.pool, func(tx pgx.Tx) error {
		q := b.queries.WithTx(tx)
		var account ClaimRollupRow
		if user == nil {
			row, err := q.ClaimRollup(ctx)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("claim due balance: %w", err)
			}
			account = row
		} else {
			row, err := q.LockBalance(ctx, *user)
			if err != nil {
				return fmt.Errorf("lock balance: %w", err)
			}
			account = ClaimRollupRow(row)
		}
		if err := settle(ctx, q, account.UserID, account.ComplimentarySince, account.Now); err != nil {
			return fmt.Errorf("settle account %s: %w", account.UserID, err)
		}
		settled = true
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("roll up balance: %w", err)
	}
	return settled, nil
}

type lot struct {
	id        uuid.UUID
	kind      string
	remaining int64
	effective time.Time
	expires   *time.Time
	spent     int64
	// lastHourCost is what the hour the lot expired in cost before it
	// expired, read only for a lot that has expired.
	lastHourCost int64
}

// payable is how much of h the lot may still cover when it is spent at
// now: it exists by now and had not expired when the usage happened. A lot
// that expired inside the hour covers the hour's cost up to its expiry,
// which earlier credit covers first. Credit granted after an hour still
// pays it, which is how new credit covers a negative balance first.
func (l *lot) payable(h *hour, now time.Time) int64 {
	switch {
	case l.remaining <= 0 || l.effective.After(now):
		return 0
	case l.live(now) || !l.expires.Before(h.at.Add(time.Hour)):
		return l.remaining
	case l.expires.After(h.at):
		return min(l.remaining, max(0, l.lastHourCost-(h.cost-h.uncovered)))
	}
	return 0
}

func (l *lot) live(now time.Time) bool {
	return !l.effective.After(now) && (l.expires == nil || l.expires.After(now))
}

type hour struct {
	at              time.Time
	cost, uncovered int64
	// unpaidSeats is the seat cost within uncovered.
	unpaidSeats                                           int64
	coveredCredit, coveredSub, coveredWaived, coveredSeat int64
}

// spend covers up to nanos of the hour from the lots pays admits, in the
// order they are spent, and returns what it covered.
func (h *hour) spend(lots []*lot, nanos int64, now time.Time, pays func(*lot) bool) int64 {
	var covered int64
	for _, l := range lots {
		if covered == nanos {
			break
		}
		if !pays(l) {
			continue
		}
		take := min(nanos-covered, l.payable(h, now))
		l.remaining, l.spent = l.remaining-take, l.spent+take
		covered += take
		if l.kind == kindSubscription {
			h.coveredSub += take
		}
	}
	h.uncovered -= covered
	h.coveredCredit += covered
	return covered
}

func anyCredit(*lot) bool { return true }

// purchasedCredit is the only credit that pays for seats.
func purchasedCredit(l *lot) bool { return l.kind == kindPurchased }

// settle runs under the account's balance lock. It reads uncovered hours and
// open lots, covers the hours, settles lots a reversal overdrew from other
// credit, and writes the balance.
func settle(ctx context.Context, q *Queries, user uuid.UUID, complimentarySince *time.Time, now time.Time) error {
	hourRows, err := q.UncoveredHours(ctx, user)
	if err != nil {
		return fmt.Errorf("read uncovered hours: %w", err)
	}
	lotRows, err := q.OpenLots(ctx, user)
	if err != nil {
		return fmt.Errorf("read lots: %w", err)
	}
	hours := make([]*hour, len(hourRows))
	for n, r := range hourRows {
		uncovered := r.CostNanos - r.CreditedNanos - r.WaivedNanos
		hours[n] = &hour{at: r.Hour, cost: r.CostNanos, uncovered: uncovered, unpaidSeats: min(uncovered, r.SeatNanos-r.SeatPaidNanos)}
	}
	lots := make([]*lot, len(lotRows))
	for n, r := range lotRows {
		l := &lot{id: r.ID, kind: r.Kind, remaining: r.RemainingNanos, effective: r.EffectiveAt, expires: r.ExpiresAt}
		lots[n] = l
		if l.remaining <= 0 || l.expires == nil || l.expires.After(now) {
			continue
		}
		last := l.expires.Truncate(time.Hour)
		if !slices.ContainsFunc(hours, func(h *hour) bool { return h.at.Equal(last) }) {
			continue
		}
		if l.lastHourCost, err = q.CostBefore(ctx, CostBeforeParams{UserID: user, Hour: last, Before: *l.expires}); err != nil {
			return fmt.Errorf("read cost before lot %s expired: %w", l.id, err)
		}
	}

	for _, debtor := range lots {
		for _, payer := range lots {
			if debtor.remaining >= 0 {
				break
			}
			if payer == debtor || payer.remaining <= 0 || !payer.live(now) {
				continue
			}
			take := min(-debtor.remaining, payer.remaining)
			payer.remaining, payer.spent = payer.remaining-take, payer.spent+take
			debtor.remaining, debtor.spent = debtor.remaining+take, debtor.spent-take
		}
	}
	for _, h := range hours {
		if complimentarySince != nil && !h.at.Add(time.Hour).Before(*complimentarySince) {
			h.coveredWaived, h.coveredSeat, h.uncovered = h.uncovered, h.unpaidSeats, 0
			continue
		}
		h.spend(lots, h.uncovered-h.unpaidSeats, now, anyCredit)
		h.coveredSeat = h.spend(lots, h.unpaidSeats, now, purchasedCredit)
	}

	var spend SpendLotsParams
	for _, l := range lots {
		if l.spent != 0 {
			spend.Ids, spend.Deltas = append(spend.Ids, l.id), append(spend.Deltas, l.spent)
		}
	}
	if len(spend.Ids) > 0 {
		if err := q.SpendLots(ctx, spend); err != nil {
			return fmt.Errorf("spend lots: %w", err)
		}
	}
	cover := CoverHoursParams{UserID: user}
	var debt int64
	for _, h := range hours {
		debt += h.uncovered
		if h.coveredCredit == 0 && h.coveredWaived == 0 {
			continue
		}
		cover.Hours = append(cover.Hours, h.at)
		cover.Credited = append(cover.Credited, h.coveredCredit)
		cover.Subscription = append(cover.Subscription, h.coveredSub)
		cover.Waived = append(cover.Waived, h.coveredWaived)
		cover.SeatPaid = append(cover.SeatPaid, h.coveredSeat)
	}
	if len(cover.Hours) > 0 {
		if err := q.CoverHours(ctx, cover); err != nil {
			return fmt.Errorf("cover hours: %w", err)
		}
	}

	month := monthStart(now)
	recheck := month.AddDate(0, 1, 0)
	balance := -debt
	for _, l := range lots {
		switch {
		case l.remaining < 0:
			balance += l.remaining
		case l.remaining > 0 && l.live(now):
			balance += l.remaining
			if l.expires != nil {
				recheck = pick.Earlier(*l.expires, recheck)
			}
		case l.remaining > 0 && l.effective.After(now) && l.effective.Before(recheck):
			recheck = l.effective
		}
	}
	spent, err := q.MonthSpent(ctx, MonthSpentParams{UserID: user, MonthStartedAt: month, MonthEndedAt: month.AddDate(0, 1, 0)})
	if err != nil {
		return fmt.Errorf("read month spend: %w", err)
	}
	if err := q.SetBalance(ctx, SetBalanceParams{
		UserID: user, BalanceNanos: balance, MonthStartedAt: month, MonthSpentNanos: spent, RecheckAt: recheck,
	}); err != nil {
		return fmt.Errorf("write balance: %w", err)
	}
	return nil
}

func monthStart(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}
