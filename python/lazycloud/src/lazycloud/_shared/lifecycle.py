from __future__ import annotations

from dataclasses import dataclass
from enum import StrEnum


class LifecycleHookName(StrEnum):
    Start = "on_start"
    Running = "on_running"
    Success = "on_success"
    Error = "on_error"
    Retry = "on_retry"
    Failure = "on_failure"
    Finish = "on_finish"
    Stop = "on_stop"


@dataclass(frozen=True, kw_only=True, slots=True)
class StartupContext:
    """What an `on_start` or `on_stop` hook learns about its container."""

    workspace: str
    container_id: str
    container_hostname: str
    handler: str


@dataclass(frozen=True, kw_only=True, slots=True)
class AttemptContext(StartupContext):
    """What a hook learns about the attempt it runs around."""

    task_id: str
    root_task_id: str
    parent_task_id: str
    """Empty when no task spawned this one."""
    attempt: int
    max_attempts: int
    duration: float = 0.0
    """Seconds the handler ran, once it returned or raised."""
    error: BaseException | None = None
    """What the handler raised."""
    retrying: bool = False
    """Whether another attempt follows the failure."""


__all__ = [
    "AttemptContext",
    "LifecycleHookName",
    "StartupContext",
]
