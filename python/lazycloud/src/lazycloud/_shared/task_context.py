from __future__ import annotations

import os
from collections.abc import Iterator
from contextlib import contextmanager
from contextvars import ContextVar, Token
from dataclasses import dataclass

from lazycloud._shared.env import ROOT_TASK_ID_ENV, TASK_ID_ENV

_TASK_ID: ContextVar[str] = ContextVar("lazycloud_task_id", default="")
_ROOT_TASK_ID: ContextVar[str] = ContextVar("lazycloud_root_task_id", default="")


@dataclass(frozen=True, slots=True)
class _TaskContextTokens:
    task: Token[str]
    root: Token[str]


def _enter_task_context(task_id: str, root_task_id: str) -> _TaskContextTokens:
    return _TaskContextTokens(
        task=_TASK_ID.set(task_id), root=_ROOT_TASK_ID.set(root_task_id or task_id)
    )


def _reset_task_context(tokens: _TaskContextTokens) -> None:
    _ROOT_TASK_ID.reset(tokens.root)
    _TASK_ID.reset(tokens.task)


@contextmanager
def task_context(task_id: str, root_task_id: str = "") -> Iterator[None]:
    tokens = _enter_task_context(task_id, root_task_id)
    try:
        yield
    finally:
        _reset_task_context(tokens)


def current_task_id() -> str:
    """The invocation this code is running for, or empty outside one."""

    return _TASK_ID.get() or os.environ.get(TASK_ID_ENV, "").strip()


def current_root_task_id() -> str:
    """The root of the call graph this invocation belongs to.

    Falls back to the invocation itself, because a call nobody spawned is the
    root of its own graph.
    """

    return _ROOT_TASK_ID.get() or os.environ.get(ROOT_TASK_ID_ENV, "").strip() or current_task_id()


__all__ = [
    "current_root_task_id",
    "current_task_id",
    "task_context",
]
