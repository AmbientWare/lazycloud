from __future__ import annotations

import os
from collections.abc import Iterator
from contextlib import contextmanager
from contextvars import ContextVar
from datetime import datetime

from lazycloud._shared.env import ROOT_TASK_ID_ENV, TASK_ID_ENV

_TASK_ID: ContextVar[str] = ContextVar("lazycloud_task_id", default="")
_ROOT_TASK_ID: ContextVar[str] = ContextVar("lazycloud_root_task_id", default="")
_DEADLINE: ContextVar[datetime | None] = ContextVar("lazycloud_task_deadline", default=None)


@contextmanager
def task_context(
    task_id: str, root_task_id: str = "", deadline: datetime | None = None
) -> Iterator[None]:
    task = _TASK_ID.set(task_id)
    root = _ROOT_TASK_ID.set(root_task_id or task_id)
    limit = _DEADLINE.set(deadline)
    try:
        yield
    finally:
        _DEADLINE.reset(limit)
        _ROOT_TASK_ID.reset(root)
        _TASK_ID.reset(task)


def current_task_id() -> str:
    """The invocation this code is running for, or empty outside one."""

    return _TASK_ID.get() or os.environ.get(TASK_ID_ENV, "").strip()


def current_root_task_id() -> str:
    """The root of the call graph this invocation belongs to.

    Falls back to the invocation itself, because a call nobody spawned is the
    root of its own graph.
    """

    return _ROOT_TASK_ID.get() or os.environ.get(ROOT_TASK_ID_ENV, "").strip() or current_task_id()


def current_task_deadline() -> datetime | None:
    """When this attempt times out, with its time zone, or None when nothing limits it."""

    return _DEADLINE.get()


__all__ = [
    "current_root_task_id",
    "current_task_deadline",
    "current_task_id",
    "task_context",
]
