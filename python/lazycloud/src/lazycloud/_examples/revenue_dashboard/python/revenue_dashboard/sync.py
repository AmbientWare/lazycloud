"""One sync: read recent transactions, rebuild the days they touch, save the ledger."""

from collections.abc import Callable, MutableMapping
from datetime import UTC, datetime, time
from typing import Any

from revenue_dashboard.models import LEDGER_KEY, Ledger, SyncFailure, Transaction, load_ledger
from revenue_dashboard.totals import daily_totals, merge_days, refetch_from

Fetch = Callable[[datetime], list[Transaction]]


class PaymentsError(RuntimeError):
    pass


def refresh_ledger(store: MutableMapping[str, Any], *, fetch: Fetch, now: datetime) -> Ledger:
    """Replace the days since the last sync with what Stripe says now.

    Each day read is rebuilt whole, so running a sync twice never counts a
    payment twice. A failed read keeps the old totals and their old refresh
    time, and records why, so the page can say the numbers are old.
    """
    ledger = load_ledger(store)
    today = now.astimezone(UTC).date()
    first = refetch_from(ledger.refreshed_at, today)
    try:
        transactions = fetch(datetime.combine(first, time.min, UTC))
    except PaymentsError as error:
        failure = SyncFailure(failed_at=now, reason=str(error))
        store[LEDGER_KEY] = ledger.model_copy(update={"failure": failure}).model_dump(mode="json")
        raise
    fresh = daily_totals(transactions, first, today)
    ledger = Ledger(refreshed_at=now, days=merge_days(ledger.days, fresh))
    store[LEDGER_KEY] = ledger.model_dump(mode="json")
    return ledger
