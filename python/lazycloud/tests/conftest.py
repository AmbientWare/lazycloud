from __future__ import annotations

import time
import weakref
from collections.abc import Iterator

import pytest
import typer
from lazycloud._terminal.streams import console
from typer.main import get_command

from tests.api_server import TOKEN, WORKSPACE, FakeApi, running_fake_api


@pytest.fixture(scope="session", autouse=True)
def cli_converted_once() -> Iterator[None]:
    converted: weakref.WeakKeyDictionary[typer.Typer, object] = weakref.WeakKeyDictionary()

    def convert(app: typer.Typer) -> object:
        if app not in converted:
            converted[app] = get_command(app)
        return converted[app]

    with pytest.MonkeyPatch.context() as monkeypatch:
        monkeypatch.setattr("typer.testing._get_command", convert)
        yield


@pytest.fixture
def fake_api(monkeypatch: pytest.MonkeyPatch) -> Iterator[FakeApi]:
    with running_fake_api() as api:
        monkeypatch.setenv("LAZYCLOUD_ENDPOINT", api.url)
        monkeypatch.setenv("LAZYCLOUD_TOKEN", TOKEN)
        monkeypatch.setenv("LAZYCLOUD_WORKSPACE", WORKSPACE)
        yield api


@pytest.fixture
def no_sleep(monkeypatch: pytest.MonkeyPatch) -> None:
    def skip(seconds: float) -> None:
        del seconds

    monkeypatch.setattr(time, "sleep", skip)


@pytest.fixture
def wide_console(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr(console, "width", 200)
