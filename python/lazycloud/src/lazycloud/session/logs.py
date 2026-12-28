from __future__ import annotations

from collections.abc import Callable, Iterator
from typing import TypeVar

from lazycloud.clients.api import retry
from lazycloud.contracts.api import ContainerLogEntry, ImageBuildLogEntry
from lazycloud.contracts.api import LogEntry as TaskLogEntry
from lazycloud.results import LogEntry, log_entry

DROPPED_STREAM_SECONDS = 600.0

EntryT = TypeVar("EntryT", bound=TaskLogEntry | ContainerLogEntry | ImageBuildLogEntry)


def resumed_stream(
    open_stream: Callable[[int, int | None], Iterator[EntryT]],
    *,
    after: int = 0,
    tail: int | None = None,
) -> Iterator[EntryT]:
    """The entries of a stream that `open_stream(after, tail)` opens again where it dropped."""
    entries: Iterator[EntryT] | None = None

    def next_entry() -> EntryT | None:
        nonlocal entries
        if entries is None:
            entries = open_stream(after, tail)
        try:
            return next(entries, None)
        except Exception:
            entries = None
            raise

    while (entry := retry(next_entry, seconds=DROPPED_STREAM_SECONDS)) is not None:
        after, tail = entry.id, None
        yield entry


def read_logs(
    open_stream: Callable[[int, int | None], Iterator[TaskLogEntry | ContainerLogEntry]],
    *,
    tail: int | None,
    after: int,
) -> Iterator[LogEntry]:
    """What a `logs(tail, after, follow)` method yields."""
    for entry in resumed_stream(open_stream, after=after, tail=tail):
        yield log_entry(entry)


__all__ = ["DROPPED_STREAM_SECONDS", "read_logs", "resumed_stream"]
