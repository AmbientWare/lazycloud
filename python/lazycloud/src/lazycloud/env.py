from __future__ import annotations

import os

from lazycloud._shared.env import CONTAINER_ID_ENV, importing_user_code_now
from lazycloud.exceptions import FunctionOperationError


def refuse_on_import(action: str) -> None:
    if importing_user_code_now():
        raise FunctionOperationError(f"{action} is unavailable while importing user code")


def is_local() -> bool:
    """Whether this process runs outside a LazyCloud container."""
    return not os.environ.get(CONTAINER_ID_ENV, "").strip()


__all__ = ["is_local", "refuse_on_import"]
