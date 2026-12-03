"""A purchase request, the rules for deciding one, and money as whole cents."""

from __future__ import annotations

import re
from datetime import datetime
from enum import StrEnum
from typing import Annotated

from pydantic import BaseModel, ConfigDict, Field, StringConstraints

MAX_AMOUNT_CENTS = 100_000_00

Name = Annotated[str, StringConstraints(strip_whitespace=True, min_length=1, max_length=60)]
Item = Annotated[str, StringConstraints(strip_whitespace=True, min_length=1, max_length=120)]
Reason = Annotated[str, StringConstraints(strip_whitespace=True, min_length=1, max_length=500)]
AmountCents = Annotated[int, Field(strict=True, gt=0, le=MAX_AMOUNT_CENTS)]

DOLLARS = re.compile(r"\$?(\d{1,3}(?:,\d{3}){1,2}|\d{1,9})(?:\.(\d{1,2}))?")


class Refusal(Exception):
    """A request the app understood and will not carry out."""


class InvalidSubmission(Refusal):
    pass


class UnknownRequest(Refusal):
    pass


class AlreadyDecided(Refusal):
    pass


def parse_dollars(text: str) -> int:
    """Whole cents from an amount a person typed, such as `1,249.50` or `$40`."""
    match = DOLLARS.fullmatch(text.strip())
    if match is None:
        raise InvalidSubmission("write the amount in dollars and cents, such as 1,249.50")
    dollars, cents = match.groups()
    return int(dollars.replace(",", "")) * 100 + int((cents or "").ljust(2, "0"))


def format_cents(cents: int) -> str:
    return f"${cents // 100:,}.{cents % 100:02d}"


class Status(StrEnum):
    PENDING = "pending"
    APPROVED = "approved"
    REJECTED = "rejected"


class Verdict(StrEnum):
    APPROVE = "approve"
    REJECT = "reject"


OUTCOMES = {Verdict.APPROVE: Status.APPROVED, Verdict.REJECT: Status.REJECTED}


class Submission(BaseModel):
    model_config = ConfigDict(extra="forbid")

    item: Item
    amount_cents: AmountCents
    reason: Reason
    requested_by: Name


class Decision(BaseModel):
    model_config = ConfigDict(extra="forbid")

    decided_by: Name


class PurchaseRequest(Submission):
    id: str
    submitted_at: datetime
    status: Status = Status.PENDING
    decided_by: str | None = None
    decided_at: datetime | None = None

    def decide(self, verdict: Verdict, by: str, at: datetime) -> PurchaseRequest:
        """The decided copy of a pending request."""
        if self.status is not Status.PENDING:
            raise AlreadyDecided(f"{self.decided_by} already {self.status} this request")
        return self.model_copy(
            update={"status": OUTCOMES[verdict], "decided_by": by, "decided_at": at}
        )
