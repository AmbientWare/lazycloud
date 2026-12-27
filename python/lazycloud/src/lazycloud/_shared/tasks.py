from __future__ import annotations

from enum import StrEnum
from typing import Literal, get_args

from pydantic import Field, model_validator

from lazycloud.contracts import ContractModel


class TaskStatus(StrEnum):
    Pending = "pending"
    Running = "running"
    Retry = "retry"
    Complete = "complete"
    Failed = "failed"
    Expired = "expired"
    Timeout = "timeout"
    Cancelled = "cancelled"


FailureKind = Literal["user_error", "timeout", "lost"]
"""Why an attempt failed: the workload's own error, its timeout, or a lost container."""

FAILURE_KINDS: tuple[FailureKind, ...] = get_args(FailureKind)


class RetryBackoff(StrEnum):
    Fixed = "fixed"
    Exponential = "exponential"


class RetryPolicy(ContractModel):
    max_attempts: int | None = Field(default=None, ge=1)
    """Attempts including the first; the workload's own default unless set."""

    delay_seconds: float = Field(default=0.0, ge=0)
    backoff: RetryBackoff = RetryBackoff.Fixed
    max_delay_seconds: float | None = Field(default=None, ge=0)
    retry_on: tuple[FailureKind, ...] = Field(default=FAILURE_KINDS, min_length=1)
    """The failures another attempt follows; every kind unless set."""

    @model_validator(mode="after")
    def max_delay_must_not_be_lower_than_base_delay(self) -> RetryPolicy:
        if self.max_delay_seconds is not None and self.max_delay_seconds < self.delay_seconds:
            msg = "max_delay_seconds cannot be lower than delay_seconds"
            raise ValueError(msg)
        return self


__all__ = [
    "FAILURE_KINDS",
    "FailureKind",
    "RetryBackoff",
    "RetryPolicy",
    "TaskStatus",
]
