from __future__ import annotations

import sys
import threading
from collections.abc import Callable
from dataclasses import dataclass, field

from lazycloud.cli.components.errors import debug_errors_enabled
from lazycloud.clients.api import ApiConnectionError, ApiError
from lazycloud.terminal import Terminal, TerminalStep

CONNECTING_POLL_SECONDS = 1.0


def command_terminal() -> Terminal:
    """Where a command shows its progress."""
    return Terminal(verbose=debug_errors_enabled())


@dataclass
class ConnectingIndicator:
    target: str
    describe: Callable[[], str | None] | None = None
    _step: TerminalStep | None = field(default=None, init=False)
    _stopped: threading.Event = field(default_factory=threading.Event, init=False)

    def start(self) -> ConnectingIndicator:
        if not sys.stderr.isatty():
            return self
        self._step = Terminal().step("Connecting", self.target)
        if self.describe is not None:
            threading.Thread(target=self._follow, daemon=True).start()
        return self

    def connected(self) -> None:
        self._stopped.set()
        if self._step is not None:
            self._step.dismiss()

    def failed(self, reason: str) -> bool:
        self._stopped.set()
        if self._step is None or self._step.finished:
            return False
        self._step.fail(f"{self.target} · {reason}")
        return True

    def _follow(self) -> None:
        describe = self.describe
        while describe is not None and not self._stopped.wait(CONNECTING_POLL_SECONDS):
            try:
                detail = describe()
            except (ApiError, ApiConnectionError):
                continue
            step = self._step
            if detail and step is not None and not self._stopped.is_set():
                step.update(f"{self.target} · {detail}")


__all__ = ["ConnectingIndicator", "command_terminal"]
