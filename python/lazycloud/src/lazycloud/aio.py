from __future__ import annotations

import threading
from collections.abc import Callable, Coroutine, Iterator
from contextlib import contextmanager
from contextvars import ContextVar
from dataclasses import dataclass, field
from functools import wraps
from typing import Any, Concatenate, Generic, ParamSpec, TypeVar

P = ParamSpec("P")
R = TypeVar("R")
T = TypeVar("T")
OwnerT = TypeVar("OwnerT")


class CallerCancelledError(BaseException):
    pass


@dataclass(slots=True)
class _Caller:
    _cancelled: bool = False
    _held: bool = False
    _end: Callable[[], None] | None = None
    _lock: threading.Lock = field(default_factory=threading.Lock)

    def cancel(self) -> None:
        with self._lock:
            self._cancelled = True
            if self._end is not None and not self._held:
                self._end()

    def check(self) -> None:
        if self._cancelled and not self._held:
            raise CallerCancelledError

    def uncancelled(self, call: Callable[[], T]) -> tuple[T, CallerCancelledError | None]:
        with self._lock:
            self._held = True
        try:
            value = call()
        finally:
            self._held = False
        return value, CallerCancelledError() if self._cancelled else None

    @contextmanager
    def ending(self, end: Callable[[], None]) -> Iterator[None]:
        with self._lock:
            self.check()
            self._end = end
        try:
            yield
        except Exception as exc:
            if self._cancelled and not self._held:
                raise CallerCancelledError from exc
            raise
        finally:
            with self._lock:
                self._end = None
        self.check()


_CALLER: ContextVar[_Caller | None] = ContextVar("lazycloud_async_caller", default=None)


async def to_thread(func: Callable[P, R], /, *args: P.args, **kwargs: P.kwargs) -> R:
    import asyncio

    caller = _Caller()
    token = _CALLER.set(caller)
    try:
        return await asyncio.to_thread(func, *args, **kwargs)
    except asyncio.CancelledError:
        caller.cancel()
        raise
    finally:
        _CALLER.reset(token)


@contextmanager
def ended_with_caller(end: Callable[[], None]) -> Iterator[None]:
    caller = _CALLER.get()
    if caller is None:
        yield
        return
    with caller.ending(end):
        yield


def uncancelled(call: Callable[[], T]) -> tuple[T, CallerCancelledError | None]:
    caller = _CALLER.get()
    return (call(), None) if caller is None else caller.uncancelled(call)


def check_caller() -> None:
    if (caller := _CALLER.get()) is not None:
        caller.check()


class AsyncTwin(Generic[OwnerT]):
    __slots__ = ("_twin",)

    def __init__(self, _twin: OwnerT) -> None:
        self._twin = _twin


def threaded(
    method: Callable[Concatenate[OwnerT, P], R],
) -> Callable[Concatenate[Any, P], Coroutine[Any, Any, R]]:
    @wraps(method)
    async def call(self: AsyncTwin[OwnerT], /, *args: P.args, **kwargs: P.kwargs) -> R:
        return await to_thread(method, self._twin, *args, **kwargs)

    return call


__all__ = [
    "AsyncTwin",
    "CallerCancelledError",
    "check_caller",
    "ended_with_caller",
    "threaded",
    "to_thread",
    "uncancelled",
]
