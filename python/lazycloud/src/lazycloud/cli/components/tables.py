from __future__ import annotations

from collections.abc import Sequence

from rich import box
from rich.console import RenderableType
from rich.table import Table

from lazycloud._terminal import formatting, theme
from lazycloud._terminal.cards import empty_state

# What a person copies into the next command is never split across lines.
_WHOLE_COLUMNS = frozenset({"id", "name"})


def resource_table(
    columns: Sequence[str],
    rows: Sequence[Sequence[object]],
    *,
    title: str | None = None,
    empty: str | None = None,
) -> RenderableType:
    if not rows and empty:
        return empty_state(empty)
    output = Table(
        title=title,
        title_justify="left",
        title_style=theme.EMPHASIS,
        box=box.SIMPLE_HEAD,
        header_style=theme.TABLE_HEADER,
        row_styles=(theme.PLAIN, theme.ROW_ALT),
        collapse_padding=True,
        pad_edge=False,
    )
    normalized_columns = [str(column) for column in columns]
    for column in normalized_columns:
        output.add_column(
            formatting.label(column),
            overflow="fold",
            no_wrap=column.strip().lower() in _WHOLE_COLUMNS,
        )
    for row in rows:
        output.add_row(
            *(
                formatting.cell(item, key=normalized_columns[index])
                for index, item in enumerate(row)
            )
        )
    return output


__all__ = ["resource_table"]
