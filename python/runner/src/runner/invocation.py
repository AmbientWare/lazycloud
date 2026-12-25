from __future__ import annotations

import inspect
from collections.abc import Callable
from typing import Any

from lazycloud._shared.callables import InvocationHandler, prepare_callable_arguments


def invoke_handler(
    handler: Callable[..., Any],
    args: tuple[Any, ...],
    kwargs: dict[str, Any],
) -> Any:
    return resolve(call_handler(handler, args, kwargs))


def call_handler(
    handler: Callable[..., Any],
    args: tuple[Any, ...],
    kwargs: dict[str, Any],
) -> Any:
    if isinstance(handler, InvocationHandler):
        return handler.invoke_arguments(args, kwargs)
    args, kwargs = prepare_callable_arguments(handler, args, kwargs)
    return handler(*args, **kwargs)


def resolve(result: Any) -> Any:
    if not inspect.isawaitable(result):
        return result
    import asyncio

    return asyncio.run(_await(result))


async def _await(value: Any) -> Any:
    return await value


__all__ = ["call_handler", "invoke_handler", "resolve"]
