from __future__ import annotations

import time
from collections.abc import Callable

from lazycloud.abstractions.disk import DiskOperationError
from lazycloud.clients.api import ApiError
from lazycloud.contracts.api import ErrorCode


def until_free(action: Callable[[], object], *, seconds: float = 120.0) -> None:
    deadline = time.monotonic() + seconds
    while True:
        try:
            action()
            return
        except (ApiError, DiskOperationError) as exc:
            api = exc if isinstance(exc, ApiError) else exc.__cause__
            if (
                not isinstance(api, ApiError)
                or api.code is not ErrorCode.conflict
                or time.monotonic() > deadline
            ):
                raise
        time.sleep(1)


def eventually(condition: Callable[[], bool], *, seconds: float) -> None:
    deadline = time.monotonic() + seconds
    while not condition():
        if time.monotonic() > deadline:
            raise AssertionError(f"condition not met within {seconds:g} seconds")
        time.sleep(1)
