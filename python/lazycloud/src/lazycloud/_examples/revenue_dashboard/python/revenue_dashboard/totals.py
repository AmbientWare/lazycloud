"""Turn Stripe transactions into daily totals, and daily totals into the two weeks on the page."""

from collections.abc import Iterable
from datetime import UTC, date, datetime, timedelta

from revenue_dashboard.models import (
    CurrencySummary,
    Dashboard,
    DayPoint,
    DayTotals,
    Ledger,
    Totals,
    Transaction,
)

HISTORY_DAYS = 14
WEEK_DAYS = 7
SYNC_MINUTES = 15
STALE_AFTER = timedelta(minutes=3 * SYNC_MINUTES)

SALE_TYPES = frozenset({"charge", "payment"})
# Stripe books these as negative amounts, except a refund that failed and came back.
REFUND_TYPES = frozenset(
    {"refund", "payment_refund", "payment_reversal", "payment_failure_refund", "refund_failure"}
)


def refetch_from(refreshed_at: datetime | None, today: date) -> date:
    """The first day to read again from Stripe.

    A day that ended before the last sync cannot gain transactions, so only the
    days since then are read, and never more than the page shows.
    """
    oldest = today - timedelta(days=HISTORY_DAYS - 1)
    if refreshed_at is None:
        return oldest
    return max(oldest, refreshed_at.astimezone(UTC).date())


def daily_totals(transactions: Iterable[Transaction], first: date, last: date) -> list[DayTotals]:
    """Totals for every day from `first` to `last`, days without sales included.

    A refund counts on the day Stripe booked it, not on the day of the sale.
    Fees, payouts and disputes are not revenue and are skipped.
    """
    days = {
        first + timedelta(days=offset): DayTotals(day=first + timedelta(days=offset))
        for offset in range((last - first).days + 1)
    }
    for transaction in transactions:
        day = days.get(transaction.created.astimezone(UTC).date())
        if day is None or transaction.type not in SALE_TYPES | REFUND_TYPES:
            continue
        totals = day.by_currency.setdefault(transaction.currency, Totals())
        if transaction.type in SALE_TYPES:
            totals.sales_cents += transaction.amount
        else:
            totals.refunds_cents -= transaction.amount
    return list(days.values())


def merge_days(stored: list[DayTotals], fresh: list[DayTotals]) -> list[DayTotals]:
    """Stored days before the first fresh one, then the fresh ones, trimmed to the history."""
    kept = [day for day in stored if day.day < fresh[0].day]
    return (kept + fresh)[-HISTORY_DAYS:]


def summarize(ledger: Ledger, *, now: datetime) -> Dashboard:
    """The last seven days against the seven before, per currency.

    The weeks end on the day of the last refresh, not today, so days nobody
    synced never show up as days without sales.
    """
    if ledger.refreshed_at is None:
        return Dashboard(refreshed_at=None, stale=True, failure=ledger.failure, currencies=[])
    last = ledger.refreshed_at.astimezone(UTC).date()
    stored = {day.day: day.by_currency for day in ledger.days}
    window = [last - timedelta(days=offset) for offset in reversed(range(HISTORY_DAYS))]
    currencies = sorted({currency for day in window for currency in stored.get(day, {})})
    return Dashboard(
        refreshed_at=ledger.refreshed_at,
        stale=now - ledger.refreshed_at > STALE_AFTER,
        failure=ledger.failure,
        currencies=[
            _summarize_currency(
                currency,
                [
                    DayPoint(day=day, totals=stored.get(day, {}).get(currency, Totals()))
                    for day in window
                ],
            )
            for currency in currencies
        ],
    )


def _summarize_currency(currency: str, points: list[DayPoint]) -> CurrencySummary:
    last_week = _add(points[:-WEEK_DAYS])
    this_week = _add(points[-WEEK_DAYS:])
    change = None
    if last_week.net_cents > 0:
        difference = this_week.net_cents - last_week.net_cents
        change = round(difference * 100 / last_week.net_cents, 1)
    return CurrencySummary(
        currency=currency,
        this_week=this_week,
        last_week=last_week,
        change_percent=change,
        days=points,
    )


def _add(points: list[DayPoint]) -> Totals:
    return Totals(
        sales_cents=sum(point.totals.sales_cents for point in points),
        refunds_cents=sum(point.totals.refunds_cents for point in points),
    )
