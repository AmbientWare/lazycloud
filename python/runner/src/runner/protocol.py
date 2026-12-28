from __future__ import annotations

import contextlib
import json
import os
import re
import socket
import sys
import threading
import time
import traceback
from collections.abc import Callable
from datetime import UTC, datetime
from typing import Annotated, Any

from lazycloud._shared.arguments import parse_json
from lazycloud._shared.errors import InvalidInputError
from lazycloud._shared.lifecycle import LifecycleHookName, LifecycleTaskContext
from lazycloud._shared.serialization import to_json_value
from lazycloud._shared.task_context import task_context
from lazycloud._shared.tasks import TaskStatus
from pydantic import BaseModel, Field, TypeAdapter, ValidationError

from runner import routed_output
from runner.handler_loading import load_handler
from runner.hooks import run_startup_hooks, run_stop_hooks, run_task_hooks, startup_context
from runner.invocation import invoke_handler
from runner.protocol_models import (
    Arguments,
    Failed,
    Invoke,
    LifecycleHooks,
    Load,
    Loaded,
    LoadFailed,
    Output,
    RunnerError,
    Stream,
    Succeeded,
)

RUNNER_FD_ENV = "LAZYCLOUD_RUNNER_FD"
MAX_HEADER_BYTES = 4 << 20
MAX_PAYLOAD_BYTES = 64 << 20
# Short enough that JSON's escapes keep two of them under a header's limit.
MAX_ERROR_TEXT = 256 << 10
PROTOCOL_ERROR_EXIT = 2
LOAD_FAILED_EXIT = 1

_SURROGATES = re.compile("[\ud800-\udfff]")
_INBOUND: TypeAdapter[Load | Invoke] = TypeAdapter(
    Annotated[Load | Invoke, Field(discriminator="type")]
)


class ProtocolError(Exception):
    pass


class Connection:
    def __init__(self, sock: socket.socket) -> None:
        self._sock = sock
        self._send_lock = threading.Lock()

    def receive(self) -> tuple[Load | Invoke, bytearray] | None:
        prefix = self._read_prefix()
        if prefix is None:
            return None
        header_length = int.from_bytes(prefix, "big")
        if header_length > MAX_HEADER_BYTES:
            raise ProtocolError(f"header of {header_length} bytes exceeds {MAX_HEADER_BYTES}")
        header = self._read(header_length)
        payload_length = int.from_bytes(self._read(4), "big")
        if payload_length > MAX_PAYLOAD_BYTES:
            raise ProtocolError(f"payload of {payload_length} bytes exceeds {MAX_PAYLOAD_BYTES}")
        payload = self._read(payload_length)
        try:
            message = _INBOUND.validate_json(header)
        except ValidationError as exc:
            raise ProtocolError(f"invalid frame header: {exc}") from None
        return message, payload

    def send(self, header: BaseModel, payload: bytes = b"") -> None:
        encoded = header.model_dump_json(exclude_none=True).encode()
        with self._send_lock:
            self._sock.sendall(
                len(encoded).to_bytes(4, "big") + encoded + len(payload).to_bytes(4, "big")
            )
            if payload:
                self._sock.sendall(payload)

    def wait_closed(self) -> None:
        while True:
            try:
                if not self._sock.recv(4096):
                    return
            except OSError:
                return

    def _read_prefix(self) -> bytearray | None:
        first = self._sock.recv(1)
        if not first:
            return None
        return bytearray(first) + self._read(3)

    def _read(self, size: int) -> bytearray:
        buffer = bytearray(size)
        view = memoryview(buffer)
        filled = 0
        while filled < size:
            count = self._sock.recv_into(view[filled:])
            if count == 0:
                raise ProtocolError("supervisor closed the socket inside a frame")
            filled += count
        return buffer


def serve(connection: Connection) -> int:
    frame = connection.receive()
    if frame is None:
        return 0
    load, _ = frame
    if not isinstance(load, Load):
        raise ProtocolError("expected load as the first frame")
    hooks = load.hooks or LifecycleHooks()
    if load.concurrency > 1 or load.http is not None:
        routed_output.install()
    try:
        handler = load_handler(load.handler)
        run_startup_hooks(hooks, load.handler)
    except KeyboardInterrupt:
        raise
    except BaseException as exc:
        _flush_output()
        connection.send(LoadFailed(type="load_failed", error=_runner_error(exc)))
        return LOAD_FAILED_EXIT
    _flush_output()
    if load.http is not None:
        from runner.http import serve_http

        code = serve_http(connection, handler, load.http)
    else:
        connection.send(Loaded(type="loaded"))
        attempt = _Attempts(handler, hooks, load.handler)
        if load.concurrency > 1:
            _serve_threads(connection, attempt, load.concurrency)
        else:
            _serve_one_at_a_time(connection, attempt)
        code = 0
    if code == 0:
        run_stop_hooks(hooks, load.handler)
        _flush_output()
    return code


def _serve_one_at_a_time(connection: Connection, attempt: _Attempts) -> None:
    while (frame := connection.receive()) is not None:
        invoke, payload = frame
        if not isinstance(invoke, Invoke):
            raise ProtocolError("load after the handler loaded")
        answer = attempt.run(invoke, payload)
        _flush_output()
        if answer is not None:
            connection.send(*answer)


def _serve_threads(connection: Connection, attempt: _Attempts, concurrency: int) -> None:
    def send_output(attempt_id: str, stream: Stream, data: str) -> None:
        for chunk in routed_output.utf8_chunks(data):
            connection.send(Output(type="output", attempt_id=attempt_id, stream=stream), chunk)

    running = threading.BoundedSemaphore(concurrency)
    while (frame := connection.receive()) is not None:
        invoke, payload = frame
        if not isinstance(invoke, Invoke):
            raise ProtocolError("load after the handler loaded")
        if not running.acquire(blocking=False):
            raise ProtocolError(f"more than {concurrency} attempts at once")

        def worker(invoke: Invoke = invoke, payload: bytearray = payload) -> None:
            try:
                with routed_output.attempt_output(invoke.attempt_id, send_output):
                    answer = attempt.run(invoke, payload)
            finally:
                # The supervisor may send the next attempt as soon as it reads the reply.
                running.release()
            if answer is not None:
                connection.send(*answer)

        threading.Thread(target=worker, name=f"attempt-{invoke.attempt_id}", daemon=True).start()


class _Attempts:
    def __init__(self, handler: Callable[..., Any], hooks: LifecycleHooks, reference: str) -> None:
        self._handler = handler
        self._hooks = hooks
        self._startup = startup_context(reference)

    def run(self, invoke: Invoke, payload: bytearray) -> tuple[Succeeded | Failed, bytes] | None:
        """The attempt's answer, or None once it timed out: the platform records that itself."""
        root = invoke.root_task_id or invoke.task_id
        context = LifecycleTaskContext(
            hook=LifecycleHookName.Running,
            task_id=invoke.task_id,
            status=TaskStatus.Running,
            root_task_id=root,
            parent_task_id=invoke.parent_task_id or "",
            workspace_name=self._startup.workspace_name,
            container_id=self._startup.container_id,
            container_hostname=self._startup.container_hostname,
            handler=self._startup.handler,
            attempt_number=invoke.attempt_number,
            max_attempts=invoke.max_attempts,
            deadline=invoke.deadline,
        )
        started = time.monotonic()
        with task_context(invoke.task_id, root, invoke.deadline):
            run_task_hooks(self._hooks, LifecycleHookName.Running, context)
            try:
                args, kwargs = _decode_arguments(payload)
                result = invoke_handler(self._handler, args, kwargs)
                encoded = _encode_result(result)
            except (KeyboardInterrupt, ProtocolError):
                raise
            except BaseException as exc:
                if invoke.deadline is not None and datetime.now(UTC) >= invoke.deadline:
                    return None
                failure = context.model_copy(
                    update={
                        "status": TaskStatus.Failed,
                        "duration_seconds": time.monotonic() - started,
                        "error_type": type(exc).__name__,
                        "error_message": _message(exc),
                        "retry_scheduled": invoke.retry_on_error,
                    }
                )
                self._run_failure_hooks(failure)
                failed = Failed(
                    type="failed", attempt_id=invoke.attempt_id, error=_runner_error(exc)
                )
                return failed, b""
            done = context.model_copy(
                update={
                    "status": TaskStatus.Complete,
                    "duration_seconds": time.monotonic() - started,
                    "result_available": True,
                }
            )
            run_task_hooks(self._hooks, LifecycleHookName.Success, done)
            run_task_hooks(self._hooks, LifecycleHookName.Finish, done)
        return Succeeded(type="succeeded", attempt_id=invoke.attempt_id), encoded

    def _run_failure_hooks(self, failure: LifecycleTaskContext) -> None:
        run_task_hooks(self._hooks, LifecycleHookName.Error, failure)
        if failure.retry_scheduled:
            final = failure.model_copy(update={"status": TaskStatus.Retry})
            run_task_hooks(self._hooks, LifecycleHookName.Retry, final)
        else:
            final = failure
            run_task_hooks(self._hooks, LifecycleHookName.Failure, final)
        run_task_hooks(self._hooks, LifecycleHookName.Finish, final)


def _message(exc: BaseException) -> str:
    try:
        return str(exc)
    except Exception:
        return f"<unprintable {type(exc).__name__}>"


def _decode_arguments(payload: bytearray) -> tuple[tuple[Any, ...], dict[str, Any]]:
    try:
        arguments = Arguments.model_validate(parse_json(payload))
    except ValueError as exc:
        raise InvalidInputError(f"invalid arguments: {exc}") from exc
    return tuple(arguments.args), arguments.kwargs


def _encode_result(result: Any) -> bytes:
    try:
        encoded = json.dumps(
            to_json_value(result), ensure_ascii=False, allow_nan=False, separators=(",", ":")
        ).encode()
    except Exception as exc:
        name = type(result).__name__
        raise ValueError(f"a {name} return value cannot be sent as JSON: {exc}") from exc
    if len(encoded) > MAX_PAYLOAD_BYTES:
        raise ValueError(
            f"encoded return value is {len(encoded)} bytes; the limit is {MAX_PAYLOAD_BYTES}"
        )
    return encoded


def _runner_error(exc: BaseException) -> RunnerError:
    cls = type(exc)
    name = (
        cls.__qualname__ if cls.__module__ == "builtins" else f"{cls.__module__}.{cls.__qualname__}"
    )
    try:
        message = str(exc)
    except Exception:
        message = f"<unprintable {name}>"
    formatted = "".join(traceback.format_exception(cls, exc, exc.__traceback__))
    # A traceback's end says where it failed.
    return RunnerError(
        type=name,
        message=_sendable(message[:MAX_ERROR_TEXT]),
        traceback=_sendable(formatted[-MAX_ERROR_TEXT:]),
    )


def _sendable(text: str) -> str:
    """Text without the lone surrogates that undecodable bytes become, which UTF-8 cannot hold."""
    return _SURROGATES.sub("\ufffd", text)


def _flush_output() -> None:
    for stream in (sys.stdout, sys.stderr):
        with contextlib.suppress(Exception):
            stream.flush()


def main() -> int:
    raw_fd = os.environ.pop(RUNNER_FD_ENV, "")
    try:
        sock = socket.socket(fileno=int(raw_fd))
    except (ValueError, OSError) as exc:
        print(
            f"lazycloud runner: {RUNNER_FD_ENV}={raw_fd!r} is not a socket descriptor: {exc}",
            file=sys.stderr,
        )
        return PROTOCOL_ERROR_EXIT
    # A subprocess holding the socket would keep it open after the runner exits.
    sock.set_inheritable(False)
    with sock:
        if sock.type != socket.SOCK_STREAM:
            print(f"lazycloud runner: {RUNNER_FD_ENV} is not a stream socket", file=sys.stderr)
            return PROTOCOL_ERROR_EXIT
        try:
            return serve(Connection(sock))
        except (ProtocolError, OSError) as exc:
            _flush_output()
            print(f"lazycloud runner: {exc}", file=sys.stderr, flush=True)
            return PROTOCOL_ERROR_EXIT


__all__ = ["MAX_HEADER_BYTES", "MAX_PAYLOAD_BYTES", "RUNNER_FD_ENV", "Connection", "main", "serve"]
