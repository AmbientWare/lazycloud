from __future__ import annotations

from uuid import UUID

import typer


def parse_id(value: str, field: str) -> UUID:
    try:
        return UUID(value)
    except ValueError:
        raise typer.BadParameter(f"{field} must be an id, not {value!r}") from None


__all__ = ["parse_id"]
