"""Waitlist records and the rule for an email address the form accepts."""

from __future__ import annotations

import hashlib
import re
from collections.abc import Mapping
from datetime import datetime
from typing import Annotated, Any

from pydantic import AfterValidator, BaseModel, ConfigDict, StringConstraints

MAX_SIGNUPS = 5_000
# The longest address a mail server accepts.
MAX_EMAIL_CHARS = 254
EMAIL_SHAPE = re.compile(r"[^@\s<>,;:\"]+@[a-z0-9-]+(\.[a-z0-9-]+)+")


def _check_shape(email: str) -> str:
    if not EMAIL_SHAPE.fullmatch(email):
        raise ValueError("enter an email address such as you@example.com")
    return email


Email = Annotated[
    str,
    StringConstraints(strip_whitespace=True, to_lower=True, max_length=MAX_EMAIL_CHARS),
    AfterValidator(_check_shape),
]


class JoinRequest(BaseModel):
    model_config = ConfigDict(extra="forbid")

    email: Email


class Joined(BaseModel):
    email: str


class Signup(BaseModel):
    id: str
    email: str
    joined_at: datetime
    confirmation_sent_at: datetime | None = None

    @classmethod
    def new(cls, email: str, *, now: datetime) -> Signup:
        return cls(id=signup_id(email), email=email, joined_at=now)


def signup_id(email: str) -> str:
    """The same address always gets the same ID, so joining twice keeps one record."""
    return hashlib.sha256(email.encode()).hexdigest()[:32]


def load_signups(signups: Mapping[str, Any]) -> list[Signup]:
    """Every signup in the map, oldest first. A signup removed while listing is skipped."""
    found = (signups.get(key) for key in signups)
    return sorted(
        (Signup.model_validate(value) for value in found if value is not None),
        key=lambda signup: signup.joined_at,
    )
