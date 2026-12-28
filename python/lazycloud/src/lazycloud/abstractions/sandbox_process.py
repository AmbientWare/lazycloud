from __future__ import annotations

import shlex
import time
from collections.abc import AsyncIterator, Callable, Iterable, Iterator, Mapping
from dataclasses import dataclass, field
from io import StringIO
from typing import TypeVar
from uuid import UUID

from lazycloud.aio import AsyncTwin, threaded, to_thread
from lazycloud.clients.workloads import PROCESS_WAIT_SECONDS, WorkloadsClient
from lazycloud.contracts.api import ProcessRequest
from lazycloud.exceptions import SandboxProcessError, SandboxProcessTimeoutError, SdkError
from lazycloud.results import ProcessInfo
from lazycloud.session.task import retry_transient

T = TypeVar("T")

SANDBOX_DIR = "/workspace"
OUTPUT_POLL_SECONDS = 0.5


@dataclass(slots=True)
class SandboxProcess:
    """A command started in a sandbox."""

    pid: int
    command: str
    _id: str = field(repr=False)
    _container: UUID = field(repr=False)
    _client: WorkloadsClient = field(repr=False)
    _ended: ProcessInfo | None = field(default=None, init=False, repr=False)

    def info(self) -> ProcessInfo:
        """The process as it is now, with the first 256 KiB of each of its outputs.

        The platform forgets a process five minutes after it exited.
        """
        return self._read(0)

    def wait(self, timeout: float | None = None) -> ProcessInfo:
        """The process once it exited, whatever its exit code.

        Raises `SandboxProcessTimeoutError` when `timeout` seconds pass first; the
        process keeps running.
        """
        waited = _Wait(self, timeout)
        while (info := waited.once()).running:
            pass
        return info

    def kill(self) -> None:
        self._call(lambda: self._client.kill_process(self._container, self._id))

    def stdout(self) -> Iterator[str]:
        """What the process writes, line by line from the first, until it exits."""
        return self._lines(lambda info: info.stdout)

    def stderr(self) -> Iterator[str]:
        """What the process writes to standard error, line by line, until it exits."""
        return self._lines(lambda info: info.stderr)

    @property
    def aio(self) -> AsyncSandboxProcess:
        return AsyncSandboxProcess(self)

    def _lines(self, output: Callable[[ProcessInfo], str]) -> Iterator[str]:
        unread = _Unread()
        while True:
            info = self._read(0)
            yield from unread.lines(output(info), ended=not info.running)
            if not info.running:
                return
            time.sleep(OUTPUT_POLL_SECONDS)

    def _read(self, wait_seconds: float) -> ProcessInfo:
        if self._ended is not None:
            return self._ended
        info = self._call(
            lambda: self._client.get_process(self._container, self._id, wait_seconds=wait_seconds)
        )
        if not info.running:
            self._ended = info
        return info

    def _call(self, call: Callable[[], T]) -> T:
        try:
            return retry_transient(call)
        except SdkError as exc:
            raise SandboxProcessError(
                f"process {self.pid} ({self.command}): {exc}",
                container_id=str(self._container),
                command=self.command,
            ) from exc


class AsyncSandboxProcess(AsyncTwin[SandboxProcess]):
    __slots__ = ()

    info = threaded(SandboxProcess.info)
    kill = threaded(SandboxProcess.kill)

    async def wait(self, timeout: float | None = None) -> ProcessInfo:
        waited = _Wait(self._twin, timeout)
        while (info := await to_thread(waited.once)).running:
            pass
        return info

    def stdout(self) -> AsyncIterator[str]:
        return self._lines(lambda info: info.stdout)

    def stderr(self) -> AsyncIterator[str]:
        return self._lines(lambda info: info.stderr)

    async def _lines(self, output: Callable[[ProcessInfo], str]) -> AsyncIterator[str]:
        import asyncio

        unread = _Unread()
        while True:
            info = await self.info()
            for line in unread.lines(output(info), ended=not info.running):
                yield line
            if not info.running:
                return
            await asyncio.sleep(OUTPUT_POLL_SECONDS)


class _Wait:
    def __init__(self, process: SandboxProcess, timeout: float | None) -> None:
        self._process = process
        self._timeout = timeout
        self._deadline = None if timeout is None else time.monotonic() + timeout

    def once(self) -> ProcessInfo:
        """The process once it exited or a few seconds passed; an error at the deadline."""
        hold = PROCESS_WAIT_SECONDS
        if self._deadline is not None:
            hold = max(0.0, min(hold, self._deadline - time.monotonic()))
        info = self._process._read(hold)
        if info.running and self._deadline is not None and time.monotonic() >= self._deadline:
            raise SandboxProcessTimeoutError(
                f"process {self._process.pid} did not exit within {self._timeout} seconds",
                container_id=str(self._process._container),
                command=self._process.command,
            )
        return info


class _Unread:
    """The lines of an output that grows, each once and only when it is whole."""

    def __init__(self) -> None:
        self._read = 0

    def lines(self, output: str, *, ended: bool) -> Iterator[str]:
        for line in StringIO(output[self._read :], newline="\n"):
            if not ended and not line.endswith("\n"):
                return
            self._read += len(line)
            yield line


def start_process(
    client: WorkloadsClient,
    container_id: UUID,
    command: str | Iterable[str],
    *,
    cwd: str,
    env: Mapping[str, str] | None,
) -> SandboxProcess:
    words = shlex.split(command) if isinstance(command, str) else [str(word) for word in command]
    line = " ".join(words)
    try:
        if not words:
            raise ValueError("the command is empty")
        request = ProcessRequest.model_validate(
            {"args": words, "cwd": cwd, **({"env": dict(env)} if env else {})}
        )
        started = client.start_process(container_id, request)
    except (SdkError, ValueError) as exc:
        raise SandboxProcessError(
            f"start {line!r}: {exc}", container_id=str(container_id), command=line
        ) from exc
    return SandboxProcess(started.pid, line, started.process_id, container_id, client)


__all__ = ["AsyncSandboxProcess", "SandboxProcess", "start_process"]
