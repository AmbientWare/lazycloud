from __future__ import annotations

from collections.abc import Iterable, Iterator, Mapping
from contextlib import contextmanager
from contextvars import ContextVar
from dataclasses import dataclass, field


class HeaderValues(Mapping[str, list[str]]):
    """The values of each header, by its name in any case."""

    __slots__ = ("_values",)

    def __init__(self, headers: Iterable[tuple[str, str]]) -> None:
        self._values: dict[str, list[str]] = {}
        for name, value in headers:
            self._values.setdefault(name.lower(), []).append(value)

    def __getitem__(self, name: str) -> list[str]:
        return self._values[name.lower()]

    def __iter__(self) -> Iterator[str]:
        return iter(self._values)

    def __len__(self) -> int:
        return len(self._values)

    def __repr__(self) -> str:
        return repr(self._values)


@dataclass(frozen=True, slots=True)
class Request:
    """The HTTP request an endpoint answers."""

    method: str
    path: str
    query: Mapping[str, list[str]]
    headers: Mapping[str, list[str]] = field(repr=False)
    """The values of each header, by its name in any case."""
    body: bytes = field(repr=False)
    """The body as it was sent, which a signature is checked against."""


_REQUEST: ContextVar[Request] = ContextVar("lazycloud_request")


@contextmanager
def answering(request: Request) -> Iterator[None]:
    token = _REQUEST.set(request)
    try:
        yield
    finally:
        _REQUEST.reset(token)


def answered_request() -> Request | None:
    return _REQUEST.get(None)


__all__ = ["HeaderValues", "Request", "answered_request", "answering"]
