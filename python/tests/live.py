from __future__ import annotations

import os
import time
from collections.abc import Callable

import pytest
from lazycloud.contracts.api import ErrorCode
from lazycloud.exceptions import ApiError

ENDPOINT = os.environ.get("LAZYCLOUD_TEST_ENDPOINT", "")
TOKEN = os.environ.get("LAZYCLOUD_TEST_TOKEN", "")
WORKSPACE = os.environ.get("LAZYCLOUD_TEST_WORKSPACE", "")


@pytest.fixture
def live(isolated_environment: None, monkeypatch: pytest.MonkeyPatch) -> None:
    if not (ENDPOINT and TOKEN and WORKSPACE):
        pytest.skip(
            "needs a running platform: set LAZYCLOUD_TEST_ENDPOINT, "
            "LAZYCLOUD_TEST_TOKEN and LAZYCLOUD_TEST_WORKSPACE"
        )
    monkeypatch.setenv("LAZYCLOUD_ENDPOINT", ENDPOINT)
    monkeypatch.setenv("LAZYCLOUD_TOKEN", TOKEN)
    monkeypatch.setenv("LAZYCLOUD_WORKSPACE", WORKSPACE)


def until_free(action: Callable[[], object], *, seconds: float = 120.0) -> None:
    deadline = time.monotonic() + seconds
    while True:
        try:
            action()
            return
        except ApiError as exc:
            if exc.code is not ErrorCode.conflict or time.monotonic() > deadline:
                raise
        time.sleep(1)


def eventually(condition: Callable[[], bool], *, seconds: float) -> None:
    deadline = time.monotonic() + seconds
    while not condition():
        if time.monotonic() > deadline:
            raise AssertionError(f"condition not met within {seconds:g} seconds")
        time.sleep(1)
