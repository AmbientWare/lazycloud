from __future__ import annotations

import asyncio
import inspect
import sys
import traceback
import types
from collections.abc import AsyncIterable, AsyncIterator, Callable, Iterator
from concurrent.futures import ThreadPoolExecutor
from contextvars import copy_context
from functools import cached_property, partial
from typing import Annotated, Any, Union, cast, get_args, get_origin

from lazycloud._shared.arguments import parse_json
from lazycloud._shared.callables import argument_reader, type_hints
from lazycloud._shared.errors import InvalidInputError
from lazycloud.abstractions.web import (
    POSITIONAL_KINDS,
    AsgiMessage,
    AsgiReceive,
    AsgiSend,
    RealtimeContext,
    accepts_positional,
)
from lazycloud.values import encode_value

FAILED_CODE = 1011
REFUSED_CODE = 1007
MAX_REASON_BYTES = 123
_STREAM_ENDED = object()


class _MessageRefusedError(Exception):
    """The client sent a message of another type than the handler takes."""


class RealtimeApp:
    def __init__(self, handler: Callable[..., Any], concurrency: int) -> None:
        self.handler = handler
        self.pool = ThreadPoolExecutor(max_workers=concurrency, thread_name_prefix="realtime")

    async def __call__(self, scope: AsgiMessage, receive: AsgiReceive, send: AsgiSend) -> None:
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
                except _MessageRefusedError as exc:
                    await send(
                        {
                            "type": "websocket.close",
                            "code": REFUSED_CODE,
                            "reason": _close_reason(str(exc)),
                        }
                    )
                    return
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
    ) -> AsyncIterator[AsgiMessage]:
        loop = asyncio.get_running_loop()
        variables = copy_context()

        async def run(call: Callable[..., Any], *args: Any) -> Any:
            return await loop.run_in_executor(self.pool, partial(variables.run, call, *args))

        output = await _resolve_awaitable(await run(self._call, context, payload))
        if isinstance(output, AsyncIterable):
            async for item in cast("AsyncIterable[Any]", output):
                if answer := _realtime_answer(await _resolve_awaitable(item)):
                    yield answer
        elif isinstance(output, Iterator):
            while (item := await run(next, output, _STREAM_ENDED)) is not _STREAM_ENDED:
                if answer := _realtime_answer(await _resolve_awaitable(item)):
                    yield answer
        elif answer := _realtime_answer(output):
            yield answer

    def _call(self, context: RealtimeContext, payload: str | bytes) -> Any:
        if not accepts_positional(self.handler, 1):
            return self.handler()
        read = self._read_message
        try:
            message = read(payload)
        except InvalidInputError as exc:
            raise _MessageRefusedError(str(exc)) from exc
        if accepts_positional(self.handler, 2):
            return self.handler(context, message)
        return self.handler(message)

    @cached_property
    def _read_message(self) -> Callable[[str | bytes], Any]:
        return _message_reader(self.handler)


async def _send_not_found(send: AsgiSend) -> None:
    headers = [(b"content-type", b"text/plain; charset=utf-8")]
    await send({"type": "http.response.start", "status": 404, "headers": headers})
    await send({"type": "http.response.body", "body": b"not found"})


def _websocket_payload(message: AsgiMessage) -> str | bytes:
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
            return read(message if isinstance(message, str) else _text(message))
        try:
            value = parse_json(message)
        except ValueError:
            raise InvalidInputError("invalid argument message: it is not JSON") from None
        return read(value)

    return read_message


def _text(message: bytes) -> str:
    try:
        return message.decode()
    except UnicodeDecodeError:
        raise InvalidInputError("invalid argument message: it is not UTF-8 text") from None


def _close_reason(text: str) -> str:
    return text.encode()[:MAX_REASON_BYTES].decode(errors="ignore")


def _plain_types(annotation: Any) -> set[Any]:
    origin = get_origin(annotation)
    if origin is Annotated:
        return _plain_types(get_args(annotation)[0])
    if origin is Union or origin is types.UnionType:
        return {kind for member in get_args(annotation) for kind in _plain_types(member)}
    return {annotation}


def _realtime_answer(output: Any) -> AsgiMessage | None:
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
