from __future__ import annotations

import json
from pathlib import Path

import typer
from pydantic import JsonValue
from rich.json import JSON
from rich.text import Text

from lazycloud._terminal import theme
from lazycloud._terminal.streams import console, error_console
from lazycloud.cli.components.output import emit, json_output_enabled
from lazycloud.cli.result_output import write_result


def emit_result(ctx: typer.Context, value: JsonValue, *, output: Path | None = None) -> None:
    if output is not None:
        write_result(value, output)
    if json_output_enabled(ctx):
        emit(ctx, payload=value, view="")
        return
    console.print()
    if isinstance(value, str):
        console.print(value, markup=False, highlight=False, soft_wrap=True)
    else:
        console.print(JSON(json.dumps(value, ensure_ascii=False)), soft_wrap=True)
    if output is not None:
        error_console.print(Text(f"Saved {output}", style=theme.MUTED))


__all__ = ["emit_result"]
