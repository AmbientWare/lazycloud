from __future__ import annotations

from collections.abc import Callable
from typing import TYPE_CHECKING

from lazycloud._shared.resources import binary_size

if TYPE_CHECKING:
    from pydantic import ValidationError
    from pydantic_core import ErrorDetails


def _cores(millis: int) -> str:
    return f"{millis / 1000:g}"


def _mebibytes(count: int) -> str:
    return binary_size(count * 1024**2)


_AMOUNTS: dict[str, tuple[str, Callable[[int], str]]] = {
    "resources.cpu_millis": ("cpu", _cores),
    "resources.cpu_limit_millis": ("cpu limit", _cores),
    "resources.memory_mib": ("memory", _mebibytes),
    "resources.memory_limit_mib": ("memory limit", _mebibytes),
    "resources.disk_mib": ("disk", _mebibytes),
}
_BOUNDS = {"less_than_equal": ("le", "at most"), "greater_than_equal": ("ge", "at least")}


def option_problems(error: ValidationError) -> str:
    return "; ".join(_problem(item) for item in error.errors())


def _problem(item: ErrorDetails) -> str:
    path = ".".join(str(part) for part in item["loc"])
    if path not in _AMOUNTS or item["type"] not in _BOUNDS or "ctx" not in item:
        return f"{path}: {item['msg']}"
    option, shown = _AMOUNTS[path]
    bound, words = _BOUNDS[item["type"]]
    return f"{option} must be {words} {shown(item['ctx'][bound])}, not {shown(item['input'])}"


__all__ = ["option_problems"]
