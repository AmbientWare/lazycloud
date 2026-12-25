from __future__ import annotations

from pathlib import Path

import typer
from rich.pretty import Pretty
from rich.text import Text

from lazycloud._terminal import theme
from lazycloud._terminal.streams import console, error_console
from lazycloud.cli.components.output import emit, json_output_enabled
from lazycloud.cli.result_output import json_result, write_result


def emit_python_result(ctx: typer.Context, value: object, *, output: Path | None = None) -> None:
    if output is not None:
        write_result(value, output)
    if json_output_enabled(ctx):
        emit(ctx, payload=json_result(value), view="")
        return
    console.print()
    if isinstance(value, str):
        console.print(value, markup=False, highlight=False)
    else:
        console.print(Pretty(value))
    if output is not None:
        error_console.print(Text(f"Saved {output}", style=theme.MUTED))


__all__ = ["emit_python_result"]
