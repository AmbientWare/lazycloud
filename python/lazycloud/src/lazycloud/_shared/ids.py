from __future__ import annotations

from uuid import UUID


def canonical_id(value: str) -> str | None:
    try:
        return str(UUID(value))
    except ValueError:
        return None


__all__ = ["canonical_id"]
