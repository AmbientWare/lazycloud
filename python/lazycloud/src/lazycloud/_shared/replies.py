from __future__ import annotations

from collections.abc import Mapping
from dataclasses import dataclass, field
from typing import Generic, TypeVar

Body = TypeVar("Body")


@dataclass(frozen=True, slots=True)
class Reply(Generic[Body]):
    """What an endpoint returns to choose its status or headers.

    `body` is sent as a plain result is: text and bytes as they are, the rest as
    JSON, each with its content type unless `headers` has another. A header with
    several values is given as a list. Return `Reply[T]` to give clients the
    body's type.
    """

    body: Body
    status_code: int = 200
    headers: Mapping[str, str | list[str]] = field(default_factory=dict[str, str | list[str]])


__all__ = ["Reply"]
