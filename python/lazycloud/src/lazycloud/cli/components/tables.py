from __future__ import annotations

from collections.abc import Sequence

from rich import box
from rich.console import RenderableType
from rich.table import Table
from rich.text import Text

from lazycloud._terminal import formatting, theme
from lazycloud._terminal.cards import empty_state

_WHOLE_COLUMNS = frozenset({"id", "name"})
_WHOLE_CELL_WIDTH = 10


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
    cells = [
        [formatting.cell(item, key=column) for column, item in zip(columns, row, strict=True)]
        for row in rows
    ]
    for index, column in enumerate(columns):
        output.add_column(
            formatting.label(column),
            overflow="fold",
            no_wrap=column.strip().lower() in _WHOLE_COLUMNS
            or all(_fits_whole(row[index]) for row in cells),
        )
    for row in cells:
        output.add_row(*row)
    return output


def _fits_whole(cell: RenderableType) -> bool:
    return isinstance(cell, Text) and cell.cell_len <= _WHOLE_CELL_WIDTH


__all__ = ["resource_table"]
