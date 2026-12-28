from __future__ import annotations

from enum import StrEnum
from typing import Literal, get_args

from pydantic import Field, model_validator

from lazycloud.contracts import ContractModel

RetryKind = Literal["user_error", "timeout", "lost"]
"""A failure another attempt may follow: its own error, its timeout, or a lost container."""

RETRY_KINDS: tuple[RetryKind, ...] = get_args(RetryKind)


class Backoff(StrEnum):
    fixed = "fixed"
    exponential = "exponential"


class RetryPolicy(ContractModel):
    """The attempts after a failure. Delays are in seconds."""

    max_attempts: int | None = Field(default=None, ge=1)
    """Attempts including the first; the workload's own default unless set."""

    delay: float = Field(default=0.0, ge=0)
    backoff: Backoff = Backoff.fixed
    max_delay: float | None = Field(default=None, ge=0)
    retry_on: tuple[RetryKind, ...] = Field(default=RETRY_KINDS, min_length=1)
    """The failures another attempt follows; every kind unless set."""

    @model_validator(mode="after")
    def _delays_fit(self) -> RetryPolicy:
        if self.max_delay is not None and self.max_delay < self.delay:
            raise ValueError("max_delay cannot be lower than delay")
        return self


__all__ = [
    "RETRY_KINDS",
    "Backoff",
    "RetryKind",
    "RetryPolicy",
]
