"""Records shared by the queries, the report text and the run log."""

from __future__ import annotations

from datetime import date, timedelta
from enum import StrEnum

from pydantic import BaseModel


class Week(BaseModel):
    """Seven days from a Monday. `end` is the next Monday, which the week leaves out."""

    start: date
    end: date

    @classmethod
    def starting(cls, start: date) -> Week:
        if start.weekday() != 0:
            raise ValueError(f"{start} is not a Monday")
        return cls(start=start, end=start + timedelta(days=7))

    @classmethod
    def last_complete(cls, today: date) -> Week:
        return cls.starting(today - timedelta(days=today.weekday() + 7))

    def previous(self) -> Week:
        return Week.starting(self.start - timedelta(days=7))

    @property
    def label(self) -> str:
        last = self.end - timedelta(days=1)
        return f"{self.start:%b} {self.start.day} to {last:%b} {last.day}, {last.year}"


class Totals(BaseModel):
    """One row of `queries/totals.sql`."""

    orders: int
    revenue_cents: int
    customers: int
    refunds: int


class ProductSales(BaseModel):
    """One row of `queries/top_products.sql`."""

    product: str
    orders: int
    revenue_cents: int


class Figures(BaseModel):
    """Everything the queries returned for one week and the week before it."""

    week: Week
    totals: Totals
    previous: Totals
    top_products: list[ProductSales]


class Report(BaseModel):
    """The week's figures, and the commentary when the model wrote one that passed the check."""

    figures: Figures
    commentary: str | None


class Channel(StrEnum):
    EMAIL = "email"
    SLACK = "slack"


class RunRecord(BaseModel):
    """The report one run built and the channels that have accepted it."""

    report: Report
    delivered: list[Channel] = []


class SendResult(BaseModel):
    week: str
    delivered: list[Channel]
