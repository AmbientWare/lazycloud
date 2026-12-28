from __future__ import annotations

from enum import StrEnum
from typing import TYPE_CHECKING, Any, Literal, get_args

from pydantic import Field, ValidationError, model_validator

from lazycloud._shared.errors import rejected_values
from lazycloud.contracts import ContractModel
from lazycloud.exceptions import ProgramError

RetryKind = Literal["user_error", "timeout", "lost"]
"""A failure another attempt may follow: its own error, its timeout, or a lost container."""

RETRY_KINDS: tuple[RetryKind, ...] = get_args(RetryKind)


class Backoff(StrEnum):
    fixed = "fixed"
    exponential = "exponential"


class OptionModel(ContractModel):
    # Type checkers read the arguments of each class off its fields, which these would hide.
    if not TYPE_CHECKING:

        def __init__(self, /, **values: Any) -> None:
            try:
                super().__init__(**values)
            except ValidationError as exc:
                raise self._refused(exc) from exc

        def __setattr__(self, name: str, value: Any) -> None:
            try:
                super().__setattr__(name, value)
            except ValidationError as exc:
                raise self._refused(exc) from exc

    def _refused(self, error: ValidationError) -> ProgramError:
        return ProgramError(f"{type(self).__name__}: {rejected_values(error)}")


class RetryPolicy(OptionModel):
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


class Autoscaler(OptionModel):
    """How many containers a workload wants for the work it can see.

    `min_containers` is a floor held with nothing queued — containers already up
    when a call arrives, so it does not pay for a start. For a function the floor
    also decides the keep-warm window: a container that retires itself after an
    idle window cannot be part of a count that is supposed to persist, so
    declaring a floor makes the window infinite and the autoscaler the only
    thing that removes one.
    """

    min_containers: int = Field(default=0, ge=0)
    max_containers: int = Field(default=1, ge=1)
    tasks_per_container: int = Field(default=1, gt=0)

    @model_validator(mode="after")
    def _bounds_fit(self) -> Autoscaler:
        if self.min_containers > self.max_containers:
            msg = "min_containers cannot exceed max_containers"
            raise ValueError(msg)
        return self


__all__ = ["RETRY_KINDS", "Autoscaler", "Backoff", "RetryKind", "RetryPolicy"]
