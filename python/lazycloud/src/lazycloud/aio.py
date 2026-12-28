from __future__ import annotations

from collections.abc import Callable, Coroutine
from functools import wraps
from typing import Any, Concatenate, Generic, ParamSpec, TypeVar

P = ParamSpec("P")
R = TypeVar("R")
OwnerT = TypeVar("OwnerT")


async def to_thread(func: Callable[P, R], *args: P.args, **kwargs: P.kwargs) -> R:
    import asyncio

    return await asyncio.to_thread(func, *args, **kwargs)


class AsyncTwin(Generic[OwnerT]):
    """The asyncio form of an object, whose blocking calls run in a thread."""

    __slots__ = ("_twin",)

    def __init__(self, _twin: OwnerT) -> None:
        self._twin = _twin


def threaded(
    method: Callable[Concatenate[OwnerT, P], R],
) -> Callable[Concatenate[Any, P], Coroutine[Any, Any, R]]:
    """A method of an `AsyncTwin` that runs the same one of its twin in a thread."""

    @wraps(method)
    async def call(self: AsyncTwin[OwnerT], *args: P.args, **kwargs: P.kwargs) -> R:
        return await to_thread(method, self._twin, *args, **kwargs)

    return call


__all__ = ["AsyncTwin", "threaded", "to_thread"]
