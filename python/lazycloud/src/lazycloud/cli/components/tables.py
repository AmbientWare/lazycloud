from __future__ import annotations

from collections.abc import Sequence
from dataclasses import dataclass

from rich import box
from rich.console import Console, ConsoleOptions, RenderableType, RenderResult
from rich.table import Table
from rich.text import Text

from lazycloud._terminal import formatting, theme
from lazycloud._terminal.cards import empty_state

_WHOLE_COLUMNS = frozenset({"id", "name"})
_WHOLE_CELL_WIDTH = 10
_FOLDED_CELL_WIDTH = 4
_COLUMN_PADDING = 2


def resource_table(
    columns: Sequence[str],
    rows: Sequence[Sequence[object]],
    *,
    title: str | None = None,
    empty: str | None = None,
) -> RenderableType:
    if not rows and empty:
        return empty_state(empty)
    cells = [
        [formatting.cell(item, key=column) for column, item in zip(columns, row, strict=True)]
        for row in rows
    ]
    return _ResourceTable(columns, cells, title)


@dataclass(frozen=True, slots=True)
class _ResourceTable:
    columns: Sequence[str]
    rows: Sequence[Sequence[RenderableType]]
    title: str | None

    def __rich_console__(self, console: Console, options: ConsoleOptions) -> RenderResult:
        output = Table(
            title=self.title,
            title_justify="left",
            title_style=theme.EMPHASIS,
            box=box.SIMPLE_HEAD,
            header_style=theme.TABLE_HEADER,
            row_styles=(theme.PLAIN, theme.ROW_ALT),
            collapse_padding=True,
            pad_edge=False,
        )
        whole = self._whole_columns(options.max_width)
        for index, column in enumerate(self.columns):
            output.add_column(formatting.label(column), overflow="fold", no_wrap=index in whole)
        for row in self.rows:
            output.add_row(*row)
        yield output

    def _whole_columns(self, available: int) -> set[int]:
        names = [column.strip().lower() for column in self.columns]
        widths = [self._width(index) for index in range(len(names))]
        named = {index for index, name in enumerate(names) if name in _WHOLE_COLUMNS}
        short = {index for index, width in enumerate(widths) if width <= _WHOLE_CELL_WIDTH}
        ids = {index for index, name in enumerate(names) if name == "id"}
        for whole in (named | short, named, ids):
            needed = sum(
                (width if index in whole else min(width, _FOLDED_CELL_WIDTH)) + _COLUMN_PADDING
                for index, width in enumerate(widths)
            )
            if needed <= available:
                return whole
        return set()

    def _width(self, index: int) -> int:
        cells = [row[index] for row in self.rows]
        return max(
            len(self.columns[index]),
            *(cell.cell_len if isinstance(cell, Text) else _WHOLE_CELL_WIDTH + 1 for cell in cells),
        )


__all__ = ["resource_table"]
