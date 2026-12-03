from __future__ import annotations

import time
from contextlib import AbstractContextManager, nullcontext
from dataclasses import dataclass, field


@dataclass
class ScriptedTerminal:
    script: list[bytes]
    written: bytearray = field(default_factory=bytearray)
    resized: bool = True

    @property
    def term(self) -> str:
        return "xterm"

    @property
    def signal_exit_code(self) -> int | None:
        return None

    def activate(self) -> AbstractContextManager[None]:
        return nullcontext()

    def size(self) -> tuple[int, int]:
        return (100, 30)

    def read(self, timeout_seconds: float) -> bytes | None:
        time.sleep(timeout_seconds)
        return self.script.pop(0) if self.script else None

    def write(self, data: bytes) -> None:
        self.written.extend(data)

    def take_resize(self) -> bool:
        resized, self.resized = self.resized, False
        return resized
