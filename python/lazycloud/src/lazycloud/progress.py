from __future__ import annotations

from collections.abc import Callable, Iterator
from contextlib import contextmanager
from contextvars import ContextVar
from dataclasses import dataclass
from datetime import datetime
from typing import TYPE_CHECKING, Literal

from lazycloud._shared.timestamps import utc_now

if TYPE_CHECKING:
    from lazycloud.contracts.api import TaskPendingProgress, TaskPendingReason
    from lazycloud.results import PendingReason
    from lazycloud.terminal import Terminal, TerminalStep

PENDING_NOTICE_DELAY_SECONDS = 5


@dataclass(frozen=True, slots=True)
class PendingProgress:
    """Why a call has not started yet. Its `reason` is empty once the call has."""

    task_id: str
    reason: PendingReason | Literal[""] = ""
    message: str = ""
    since: datetime | None = None
    pending_since: datetime | None = None


_report: ContextVar[Callable[[PendingProgress], None] | None] = ContextVar(
    "pending_progress", default=None
)


@contextmanager
def progress(report: Callable[[PendingProgress], None]) -> Iterator[None]:
    """Tell `report` why the calls and waits in this context have not started.

    It is called when the reason changes, and with an empty reason once the call
    runs. This does not turn terminal output on.
    """
    token = _report.set(report)
    try:
        yield
    finally:
        _report.reset(token)


def progress_observed() -> bool:
    return _report.get() is not None


@dataclass
class PendingProgressReporter:
    terminal: Terminal | None = None
    step: TerminalStep | None = None
    _last: tuple[TaskPendingReason, datetime, str] | None = None
    _displayed: tuple[TaskPendingReason, datetime, str] | None = None

    def update(self, task_id: str, pending: TaskPendingProgress | None) -> None:
        key = (pending.reason, pending.since, pending.message) if pending else None
        if key != self._last:
            self._last = key
            report = _report.get()
            if report is not None:
                report(_pending_progress(task_id, pending))
        if pending is None:
            if self._displayed is not None:
                self._show(task_id, None)
            self._displayed = None
            return
        elapsed = (utc_now() - pending.pending_since).total_seconds()
        if elapsed < PENDING_NOTICE_DELAY_SECONDS or key == self._displayed:
            return
        self._displayed = key
        self._show(task_id, pending)

    def _show(self, task_id: str, pending: TaskPendingProgress | None) -> None:
        if self.step is not None:
            self.step.pending_progress(task_id, pending)
        elif self.terminal is not None:
            self.terminal.pending_progress(task_id, pending)


def _pending_progress(task_id: str, pending: TaskPendingProgress | None) -> PendingProgress:
    if pending is None:
        return PendingProgress(task_id)
    return PendingProgress(
        task_id, pending.reason, pending.message, pending.since, pending.pending_since
    )


__all__ = [
    "PENDING_NOTICE_DELAY_SECONDS",
    "PendingProgress",
    "PendingProgressReporter",
    "progress",
    "progress_observed",
]
