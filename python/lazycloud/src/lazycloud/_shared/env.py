from __future__ import annotations

import os
from collections.abc import Iterator, Mapping
from contextlib import contextmanager
from contextvars import ContextVar

IMPORTING_USER_CODE_ENV = "IMPORTING_USER_CODE"
CONTAINER_ID_ENV = "CONTAINER_ID"
ROOT_TASK_ID_ENV = "ROOT_TASK_ID"
TASK_ID_ENV = "TASK_ID"


_IMPORTING_USER_CODE: ContextVar[bool] = ContextVar(
    "lazycloud_importing_user_code",
    default=False,
)


@contextmanager
def importing_user_code() -> Iterator[None]:
    token = _IMPORTING_USER_CODE.set(True)
    try:
        yield
    finally:
        _IMPORTING_USER_CODE.reset(token)


def importing_user_code_now(env: Mapping[str, str] | None = None) -> bool:
    if _IMPORTING_USER_CODE.get():
        return True
    source = env if env is not None else os.environ
    return source.get(IMPORTING_USER_CODE_ENV, "").strip().lower() in {"1", "true", "yes", "on"}


__all__ = [
    "CONTAINER_ID_ENV",
    "IMPORTING_USER_CODE_ENV",
    "ROOT_TASK_ID_ENV",
    "TASK_ID_ENV",
    "importing_user_code",
    "importing_user_code_now",
]
