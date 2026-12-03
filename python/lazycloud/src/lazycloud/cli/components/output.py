from __future__ import annotations

import json
import sys
from dataclasses import dataclass
from typing import IO, Any

import typer
from pydantic import JsonValue
from rich.console import RenderableType

from lazycloud._shared.serialization import to_json_value
from lazycloud._terminal.cards import result_card
from lazycloud._terminal.streams import console, error_console
from lazycloud.cli.components.tables import resource_table
from lazycloud.json_contracts import parse_json_value


@dataclass(frozen=True, slots=True)
class CliContextState:
    json: bool = False
    debug: bool = False


def json_default(value: object) -> JsonValue:
    return to_json_value(value)


def parse_json_argument(raw: str) -> object:
    try:
        return parse_json_value(raw)
    except ValueError:
        return raw


def json_output_enabled(ctx: typer.Context) -> bool:
    return isinstance(ctx.obj, CliContextState) and ctx.obj.json


def print_json_line(payload: Any, *, file: IO[str]) -> None:
    file.write(json.dumps(json_default(payload), sort_keys=True) + "\n")
    file.flush()


def emit(ctx: typer.Context, *, payload: Any, view: RenderableType) -> None:
    if json_output_enabled(ctx):
        print_json_line(payload, file=sys.stdout)
        return
    console.print(view)


def print_payload(
    ctx: typer.Context,
    payload: Any,
) -> None:
    normalized = json_default(payload)
    emit(
        ctx,
        payload=normalized,
        view=result_card(normalized),
    )


def write_stream(value: str, *, error: bool = False) -> None:
    target = error_console if error else console
    target.file.write(value)
    target.file.flush()


def table(
    resource: str,
    columns: list[str],
    rows: list[list[Any]],
    *,
    title: str | None = None,
    empty: str | None = None,
) -> RenderableType:
    return resource_table(
        columns,
        rows,
        title=title,
        empty=empty or f"No {resource.lower()} found.",
    )


__all__ = [
    "emit",
    "json_default",
    "json_output_enabled",
    "parse_json_argument",
    "print_json_line",
    "print_payload",
    "table",
    "write_stream",
]
