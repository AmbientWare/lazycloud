from __future__ import annotations

from enum import Enum


class StringEnum(str, Enum):
    __str__ = str.__str__


__all__ = ["StringEnum"]
