from __future__ import annotations

import inspect
from collections.abc import Callable
from typing import Any

from lazycloud._shared.callables import InvocationHandler, prepare_callable_arguments
from lazycloud._shared.function_payloads import FunctionPayloadEncoding

from runner.protocol_models import Encoding


def invoke_handler(
    handler: Callable[..., Any],
    args: tuple[Any, ...],
    kwargs: dict[str, Any],
    *,
    encoding: Encoding,
) -> Any:
    result = call_handler(handler, args, kwargs, FunctionPayloadEncoding(encoding.value))
    if inspect.isawaitable(result):
        import asyncio

        return asyncio.run(_await(result))
    return result


def call_handler(
    handler: Callable[..., Any],
    args: tuple[Any, ...],
    kwargs: dict[str, Any],
    encoding: FunctionPayloadEncoding,
) -> Any:
    if isinstance(handler, InvocationHandler):
        return handler.invoke_arguments(args, kwargs, encoding=encoding)
    args, kwargs = prepare_callable_arguments(handler, args, kwargs, encoding=encoding)
    return handler(*args, **kwargs)


async def _await(value: Any) -> Any:
    return await value


__all__ = ["call_handler", "invoke_handler"]
