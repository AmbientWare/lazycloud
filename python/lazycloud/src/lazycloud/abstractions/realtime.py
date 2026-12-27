from __future__ import annotations

import asyncio
import inspect
import sys
import traceback
import types
from collections.abc import AsyncIterable, AsyncIterator, Callable
from concurrent.futures import ThreadPoolExecutor
from contextvars import copy_context
from functools import cached_property, partial
from typing import Annotated, Any, Union, cast, get_args, get_origin

from lazycloud._shared.arguments import parse_json
from lazycloud._shared.callables import argument_reader, type_hints
from lazycloud.abstractions.endpoint import (
    POSITIONAL_KINDS,
    ASGIMessage,
    ASGIReceive,
    ASGISend,
    RealtimeContext,
    accepts_positional,
)
from lazycloud.values import encode_value

FAILED_CODE = 1011
_STREAM_ENDED = object()


class RealtimeApp:
    def __init__(self, handler: Callable[..., Any], concurrency: int) -> None:
        self.handler = handler
        self.pool = ThreadPoolExecutor(max_workers=concurrency, thread_name_prefix="realtime")

    async def __call__(self, scope: ASGIMessage, receive: ASGIReceive, send: ASGISend) -> None:
        if scope.get("type") != "websocket":
            await _send_not_found(send)
            return
        context = RealtimeContext(scope=scope)
        await send({"type": "websocket.accept"})
        while True:
            message = await receive()
            if message["type"] == "websocket.disconnect":
                return
            if message["type"] != "websocket.receive":
                continue
            answers = self._answers(context, _websocket_payload(message))
            while True:
                try:
                    answer = await anext(answers, None)
                except Exception:
                    print(traceback.format_exc(), file=sys.stderr, end="", flush=True)
                    await send(
                        {
                            "type": "websocket.close",
                            "code": FAILED_CODE,
                            "reason": "the handler failed",
                        }
                    )
                    return
                if answer is None:
                    break
                await send(answer)

    async def _answers(
        self, context: RealtimeContext, payload: str | bytes
    ) -> AsyncIterator[ASGIMessage]:
        loop = asyncio.get_running_loop()
        variables = copy_context()

        async def run(call: Callable[..., Any], *args: Any) -> Any:
            return await loop.run_in_executor(self.pool, partial(variables.run, call, *args))

        output = await _resolve_awaitable(await run(self._call, context, payload))
        if isinstance(output, AsyncIterable):
            async for item in cast("AsyncIterable[Any]", output):
                if answer := _realtime_answer(await _resolve_awaitable(item)):
                    yield answer
        elif isinstance(output, types.GeneratorType):
            while (item := await run(next, output, _STREAM_ENDED)) is not _STREAM_ENDED:
                if answer := _realtime_answer(await _resolve_awaitable(item)):
                    yield answer
        elif answer := _realtime_answer(output):
            yield answer

    def _call(self, context: RealtimeContext, payload: str | bytes) -> Any:
        if accepts_positional(self.handler, 2):
            return self.handler(context, self._read_message(payload))
        if accepts_positional(self.handler, 1):
            return self.handler(self._read_message(payload))
        return self.handler()

    @cached_property
    def _read_message(self) -> Callable[[str | bytes], Any]:
        return _message_reader(self.handler)


async def _send_not_found(send: ASGISend) -> None:
    headers = [(b"content-type", b"text/plain; charset=utf-8")]
    await send({"type": "http.response.start", "status": 404, "headers": headers})
    await send({"type": "http.response.body", "body": b"not found"})


def _websocket_payload(message: ASGIMessage) -> str | bytes:
    text = message.get("text")
    return text if text is not None else message["bytes"]


def _message_reader(handler: Callable[..., Any]) -> Callable[[str | bytes], Any]:
    parameters = [
        parameter.name
        for parameter in inspect.signature(handler).parameters.values()
        if parameter.kind in POSITIONAL_KINDS
    ]
    annotation = type_hints(handler).get(parameters[:2][-1], Any) if parameters else Any
    if annotation is Any:
        return lambda message: message
    kinds = _plain_types(annotation)
    read = argument_reader("message", annotation)

    def read_message(message: str | bytes) -> Any:
        if bytes in kinds and (isinstance(message, bytes) or str not in kinds):
            return message if isinstance(message, bytes) else message.encode()
        if str in kinds:
            return read(message if isinstance(message, str) else message.decode())
        return read(parse_json(message))

    return read_message


def _plain_types(annotation: Any) -> set[Any]:
    origin = get_origin(annotation)
    if origin is Annotated:
        return _plain_types(get_args(annotation)[0])
    if origin is Union or origin is types.UnionType:
        return {kind for member in get_args(annotation) for kind in _plain_types(member)}
    return {annotation}


def _realtime_answer(output: Any) -> ASGIMessage | None:
    if output is None:
        return None
    if isinstance(output, bytes | bytearray | memoryview):
        return {"type": "websocket.send", "bytes": bytes(cast("bytes", output))}
    text = output if isinstance(output, str) else encode_value(output).decode()
    return {"type": "websocket.send", "text": text}


async def _resolve_awaitable(value: Any) -> Any:
    if inspect.isawaitable(value):
        return await value
    return value


__all__ = ["RealtimeApp"]
