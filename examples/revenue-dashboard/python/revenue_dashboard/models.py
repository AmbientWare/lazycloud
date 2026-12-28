"""Records shared by the sync, the page and the map."""

from __future__ import annotations

from collections.abc import Mapping
from datetime import date, datetime
from typing import Annotated, Any

from pydantic import BaseModel, StringConstraints, computed_field

LEDGER_KEY = "ledger"

# Stripe sends three lowercase letters, such as usd.
Currency = Annotated[str, StringConstraints(pattern=r"^[a-z]{3}$")]


class Transaction(BaseModel):
    """One Stripe balance transaction: money that moved in or out of the account."""

    id: str
    type: str
    amount: int
    currency: Currency
    created: datetime


class Totals(BaseModel):
    """Sales and refunds in one currency, in its smallest unit: cents for USD, yen for JPY."""

    sales_cents: int = 0
    refunds_cents: int = 0

    @computed_field
    @property
    def net_cents(self) -> int:
        return self.sales_cents - self.refunds_cents


class DayTotals(BaseModel):
    """One UTC day. Currencies are never added together."""

    day: date
    by_currency: dict[Currency, Totals] = {}


class SyncFailure(BaseModel):
    failed_at: datetime
    reason: str


class Ledger(BaseModel):
    """Everything the page shows, stored as one map value so a reader never sees half a sync."""

    refreshed_at: datetime | None = None
    days: list[DayTotals] = []
    failure: SyncFailure | None = None


def load_ledger(store: Mapping[str, Any]) -> Ledger:
    stored = store.get(LEDGER_KEY)
    return Ledger.model_validate(stored) if stored is not None else Ledger()


class DayPoint(BaseModel):
    day: date
    totals: Totals


class CurrencySummary(BaseModel):
    currency: Currency
    this_week: Totals
    last_week: Totals
    change_percent: float | None
    days: list[DayPoint]


class Dashboard(BaseModel):
    refreshed_at: datetime | None
    stale: bool
    failure: SyncFailure | None
    currencies: list[CurrencySummary]
