from __future__ import annotations

import sys
from contextvars import ContextVar
from typing import IO

from rich.console import Console, ConsoleDimensions

_json_output_active = ContextVar("lazycloud_cli_json_output_active", default=False)


def set_json_output(enabled: bool) -> None:
    _json_output_active.set(enabled)


def json_output_active() -> bool:
    return _json_output_active.get()


_REDIRECTED_SIZE = ConsoleDimensions(10_000, 25)


class OutputConsole(Console):
    @property
    def size(self) -> ConsoleDimensions:
        if self._width is None and not self.is_terminal and "COLUMNS" not in self._environ:
            return _REDIRECTED_SIZE
        return super().size

    @size.setter
    def size(self, new_size: tuple[int, int]) -> None:
        self._width, self._height = new_size

    @property
    def file(self) -> IO[str]:
        if self._file is not None:
            stream = self._file
        elif self.stderr or json_output_active():
            stream = sys.stderr
        else:
            stream = sys.stdout
        # Live displays proxy the stream through this console; unwrap it to avoid recursion.
        return getattr(stream, "rich_proxied_file", stream)

    @file.setter
    def file(self, new_file: IO[str]) -> None:
        self._file = new_file


console = OutputConsole()
error_console = OutputConsole(stderr=True)
