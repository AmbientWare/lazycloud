from __future__ import annotations

from collections.abc import Iterable, Mapping, Sequence
from typing import TypeAlias

GOOGLE_CREDENTIALS = "GOOGLE_APPLICATION_CREDENTIALS"

ImageCredentials: TypeAlias = Mapping[str, str] | Sequence[str] | str | None


def credential_names(credentials: ImageCredentials) -> list[str]:
    if credentials is None:
        return []
    return dedupe_names([credentials] if isinstance(credentials, str) else credentials)


def dedupe_names(values: Iterable[str]) -> list[str]:
    return list(dict.fromkeys(name for value in values if (name := value.strip())))


__all__ = [
    "GOOGLE_CREDENTIALS",
    "ImageCredentials",
    "credential_names",
    "dedupe_names",
]
