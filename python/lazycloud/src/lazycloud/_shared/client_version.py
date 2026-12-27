from __future__ import annotations

from collections.abc import Callable, Iterator
from contextlib import contextmanager
from contextvars import ContextVar
from functools import cache
from importlib.metadata import version

from packaging.version import InvalidVersion, Version

RECOMMENDED_CLIENT_VERSION_HEADER = "X-Lazycloud-Recommended-Client-Version"

_version_observer: ContextVar[Callable[[str], None] | None] = ContextVar(
    "client_version_observer", default=None
)


@cache
def client_version() -> str:
    return version("lazycloud-client")


_program = "lazycloud-python"


def call_as_cli() -> None:
    """Names this process's requests as the CLI's, not a program's that uses the SDK."""
    global _program
    _program = "lazycloud-cli"


def user_agent() -> str:
    return f"{_program}/{client_version()}"


def release_is_newer(candidate: str, installed: str) -> bool:
    try:
        return Version(candidate) > Version(installed)
    except InvalidVersion:
        return False


@contextmanager
def observe_client_versions(observer: Callable[[str], None]) -> Iterator[None]:
    token = _version_observer.set(observer)
    try:
        yield
    finally:
        _version_observer.reset(token)


def report_client_version(recommended: str | None) -> None:
    observer = _version_observer.get()
    if observer is not None and recommended:
        observer(recommended)
