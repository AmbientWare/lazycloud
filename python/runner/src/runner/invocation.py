from __future__ import annotations

import inspect
from collections.abc import Callable
from typing import Any

from lazycloud._shared.callables import DecoratedHandler, prepare_callable_arguments


def prepare_arguments(
    handler: Callable[..., Any],
    args: tuple[Any, ...],
    kwargs: dict[str, Any],
) -> tuple[tuple[Any, ...], dict[str, Any]]:
    if isinstance(handler, DecoratedHandler):
        return handler._prepare(args, kwargs)
    return prepare_callable_arguments(handler, args, kwargs)


def call_handler(
    handler: Callable[..., Any],
    args: tuple[Any, ...],
    kwargs: dict[str, Any],
) -> Any:
    if isinstance(handler, DecoratedHandler):
        return handler._answer(args, kwargs)
    return handler(*args, **kwargs)


def resolve(result: Any) -> Any:
    if not inspect.isawaitable(result):
        return result
    import asyncio

    return asyncio.run(_await(result))


async def _await(value: Any) -> Any:
    return await value


__all__ = ["call_handler", "prepare_arguments", "resolve"]
