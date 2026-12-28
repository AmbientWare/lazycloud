from __future__ import annotations

import shlex
from collections.abc import Iterable


def command_words(command: str | Iterable[str]) -> tuple[str, ...]:
    if isinstance(command, str):
        return tuple(shlex.split(command))
    return tuple(str(word) for word in command)


__all__ = ["command_words"]
