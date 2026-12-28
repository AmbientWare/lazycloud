from __future__ import annotations

import json
import sys
from collections.abc import Callable, Sequence
from dataclasses import dataclass
from typing import IO, Any, Generic, Literal, TypeVar

import typer
from pydantic import BaseModel
from rich.console import RenderableType

from lazycloud._shared.serialization import to_json_value
from lazycloud._terminal.cards import notice_card, result_card
from lazycloud._terminal.streams import console, error_console
from lazycloud.cli.components.tables import resource_table
from lazycloud.clients.api import CursorPage, pages

ItemT = TypeVar("ItemT", bound=BaseModel)
PageT = TypeVar("PageT", bound=CursorPage)


@dataclass(frozen=True, slots=True)
class CliContextState:
    json: bool = False
    debug: bool = False


def json_output_enabled(ctx: typer.Context) -> bool:
    return isinstance(ctx.obj, CliContextState) and ctx.obj.json


def refuse_json(ctx: typer.Context, what: str) -> None:
    if json_output_enabled(ctx):
        raise typer.BadParameter(f"--json cannot be used with {what}")


def print_json_line(payload: Any, *, file: IO[str]) -> None:
    file.write(json.dumps(to_json_value(payload), sort_keys=True) + "\n")
    file.flush()


def emit(ctx: typer.Context, *, payload: Any, view: RenderableType) -> None:
    if json_output_enabled(ctx):
        print_json_line(payload, file=sys.stdout)
        return
    console.print(view)


@dataclass(frozen=True, slots=True)
class Rows(Generic[ItemT]):
    items: list[ItemT]
    more: bool


def first_rows(
    fetch: Callable[[str | None, int], PageT],
    items: Callable[[PageT], list[ItemT]],
    limit: int,
    *,
    page_size: int = 1000,
) -> Rows[ItemT]:
    """The first `limit` rows. `fetch` reads one page after a cursor, of at most `page_size` rows.

    `page_size` is the most the operation answers with at once.
    """
    found: list[ItemT] = []
    for page in pages(lambda cursor: fetch(cursor, min(page_size, limit))):
        found += items(page)
        if len(found) >= limit:
            return Rows(found[:limit], more=len(found) > limit or bool(page.next_cursor))
    return Rows(found, more=False)


def emit_list(ctx: typer.Context, items: Sequence[BaseModel], view: RenderableType) -> None:
    emit(ctx, payload=[item.model_dump(mode="json") for item in items], view=view)


def emit_rows(ctx: typer.Context, rows: Rows[ItemT], view: RenderableType) -> None:
    emit_list(ctx, rows.items, view)
    if rows.more:
        error_console.print(
            f"Only the first {len(rows.items)} are shown. Pass a higher --limit to see more."
        )


def emit_deleted(
    ctx: typer.Context,
    reference: object,
    *,
    key: Literal["id", "name"],
    notice: str | None = None,
    **details: object,
) -> None:
    emit(
        ctx,
        payload={key: str(reference), "deleted": True, **details},
        view=notice_card(notice or f"Deleted {reference}.", tone="success"),
    )


def print_payload(
    ctx: typer.Context,
    payload: Any,
) -> None:
    normalized = to_json_value(payload)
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
    "Rows",
    "emit",
    "emit_deleted",
    "emit_list",
    "emit_rows",
    "first_rows",
    "json_output_enabled",
    "print_json_line",
    "print_payload",
    "refuse_json",
    "table",
    "write_stream",
]
