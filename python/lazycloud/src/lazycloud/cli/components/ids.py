from __future__ import annotations

import typer

from lazycloud._shared.ids import canonical_id


def parse_id(value: str, field: str) -> str:
    selected = canonical_id(value)
    if selected is None:
        raise typer.BadParameter(f"{field} must be an id, not {value!r}")
    return selected


__all__ = ["parse_id"]
