from __future__ import annotations

from uuid import UUID

import typer


def is_id(value: str) -> bool:
    try:
        UUID(value)
    except ValueError:
        return False
    return True


def parse_id(value: str, field: str) -> UUID:
    try:
        return UUID(value)
    except ValueError:
        raise typer.BadParameter(f"{field} must be an id, not {value!r}") from None


__all__ = ["is_id", "parse_id"]
