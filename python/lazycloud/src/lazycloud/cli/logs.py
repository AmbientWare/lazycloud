from __future__ import annotations

import sys
from collections.abc import Callable, Iterable, Iterator, Sequence

import typer

from lazycloud._terminal.cards import empty_state
from lazycloud._terminal.streams import console
from lazycloud.cli.components.output import (
    emit_list,
    json_output_enabled,
    print_json_line,
    write_stream,
)
from lazycloud.contracts.api import ContainerLogEntry, LogEntry
from lazycloud.session.logs import resumed_stream

LogStream = Callable[..., Iterator[LogEntry | ContainerLogEntry]]


def print_logs(
    ctx: typer.Context, open_stream: LogStream, *, tail: int, follow: bool, timestamps: bool
) -> None:
    if not follow:
        print_entries(ctx, list(open_stream(tail=tail)), timestamps=timestamps)
        return
    entries = resumed_stream(
        lambda after, tail: open_stream(after=after, tail=tail, follow=True), tail=tail
    )
    for entry in entries:
        if json_output_enabled(ctx):
            print_json_line(entry.model_dump(mode="json"), file=sys.stdout)
        else:
            _write([entry], timestamps=timestamps)


def print_entries(
    ctx: typer.Context, entries: Sequence[LogEntry | ContainerLogEntry], *, timestamps: bool
) -> None:
    if json_output_enabled(ctx):
        emit_list(ctx, entries, "")
    elif entries:
        _write(entries, timestamps=timestamps)
    else:
        console.print(empty_state("No log lines."))


def _write(entries: Iterable[LogEntry | ContainerLogEntry], *, timestamps: bool) -> None:
    for entry in entries:
        line = f"[{entry.time.isoformat()}] {entry.data}" if timestamps else entry.data
        write_stream(line if line.endswith("\n") else f"{line}\n")


__all__ = ["print_entries", "print_logs"]
