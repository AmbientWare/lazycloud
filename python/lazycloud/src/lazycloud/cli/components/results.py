from __future__ import annotations

from pathlib import Path

import typer
from rich.pretty import Pretty
from rich.text import Text

from lazycloud._shared.serialization import to_json_value
from lazycloud._terminal import theme
from lazycloud._terminal.streams import console, error_console
from lazycloud.cli.components.errors import ClientError
from lazycloud.cli.components.output import emit, json_output_enabled
from lazycloud.cli.result_output import ResultExport, rich_display_hint


def emit_python_result(ctx: typer.Context, value: object, *, output: Path | None = None) -> None:
    export = ResultExport.from_value(value)
    if output is not None:
        export.write(output)
    if json_output_enabled(ctx):
        try:
            payload = to_json_value(value)
        except (TypeError, ValueError) as exc:
            raise ClientError(
                "The call completed, but its result cannot be represented as JSON.",
                type="result_not_json_serializable",
                title="Result requires Python output",
                hint="Omit --json to display the result, or use the Python SDK to retain its type.",
            ) from exc
        emit(ctx, payload=payload, view="")
        return
    console.print()
    if isinstance(value, str):
        console.print(value, markup=False, highlight=False)
    else:
        console.print(Pretty(value))
    if output is not None:
        error_console.print(Text(f"Saved {output}", style=theme.MUTED))
        return
    hint = rich_display_hint(export.display())
    if hint is not None:
        error_console.print(hint)


__all__ = ["emit_python_result"]
