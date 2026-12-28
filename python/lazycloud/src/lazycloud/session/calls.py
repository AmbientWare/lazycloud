from __future__ import annotations

import threading
from collections.abc import Callable, Generator, Iterator, Mapping, Sequence
from contextlib import AbstractContextManager, nullcontext
from contextvars import copy_context
from dataclasses import dataclass, field
from typing import TYPE_CHECKING, Any, Generic, TypeVar

from lazycloud._shared.callables import unchanged
from lazycloud._shared.serialization import Reference, is_list, is_tuple, no_reference
from lazycloud.clients.api import ApiClient, is_transient
from lazycloud.contracts.api import LogEntry as TaskLogEntry
from lazycloud.contracts.api import (
    Payload,
    RunTaskRequest,
    SubmitTasksRequest,
    TaskInput,
    TaskRunEvent,
)
from lazycloud.env import is_local
from lazycloud.exceptions import (
    ApiError,
    FunctionNotDeployedError,
    FunctionOperationError,
    MapSubmissionError,
    SdkError,
)
from lazycloud.progress import PendingProgressReporter
from lazycloud.results import ErrorCode, LogEntry, LogStream, TaskInfo, TaskStatus
from lazycloud.session.interrupts import cancel_tasks, uninterrupted
from lazycloud.session.task import (
    TERMINAL_STATUSES,
    Call,
    parent_task_id,
    task_input,
    wait_in_order,
)
from lazycloud.terminal import Terminal, TerminalStep

if TYPE_CHECKING:
    from lazycloud.programs import WorkloadDefinition

MAX_SUBMIT_BATCH = 1000
QUEUED_POLL_SECONDS = 1.0

R = TypeVar("R")


def map_arguments(value: Any) -> tuple[Any, ...]:
    """One `.map()` input as a call's arguments: a tuple or list holds all of them."""
    return tuple(value) if is_tuple(value) or is_list(value) else (value,)


def called_release(
    workload: WorkloadDefinition,
    *,
    client: ApiClient,
    workspace: str,
    prepare: Callable[[], str],
) -> str | None:
    """The release a call runs from here.

    Outside a container it is the preview `serve` runs, or the working tree's,
    which `prepare` uploads. In one it is None: the active release.
    """
    if not is_local():
        return None
    from lazycloud.abstractions.serve import read_serve_preview

    preview = read_serve_preview(
        kind=workload.kind.value,
        name=workload.resource_name,
        app=workload.app,
        workspace=workspace,
        client=client,
    )
    return preview.preview_id if preview is not None else prepare()


@dataclass(frozen=True, slots=True)
class FunctionCaller(Generic[R]):
    """Calls one function on the platform, whatever language it is written in.

    `read` turns the JSON of a result into the caller's type, and `replace` stands for an
    argument as `to_json_value`'s `reference` does. Calls run `release_id`, or the active
    release when it is None.
    """

    client: ApiClient
    workspace: str
    app: str
    name: str
    read: Callable[[Any], R] = unchanged
    release_id: str | None = None
    terminal: Terminal | None = None
    replace: Reference = no_reference

    def input(self, args: tuple[Any, ...], kwargs: Mapping[str, Any]) -> TaskInput:
        return task_input(args, kwargs, workspace=self.workspace, replace=self.replace)

    def run(self, given: TaskInput) -> R:
        """Run one call and return its value. Ctrl-C or a connection that stays lost cancels it."""
        request = RunTaskRequest(input=given, **self._target())
        with self._step() as step:
            events = self.client.run_task(self.workspace, self.app, self.name, request)
            try:
                admitted, interrupted = uninterrupted(lambda: next(events, None))
            except SdkError as exc:
                error = self._admission_error(exc)
                if error is exc:
                    raise
                raise error from exc
            if admitted is None or admitted.task is None:
                events.close()
                msg = "the run stream ended before it named the admitted task"
                raise FunctionOperationError(msg)
            call = self._call(admitted.task)
            if interrupted is not None:
                events.close()
                self._cancel(call, step)
                raise interrupted
            step.update(f"{call.id} {admitted.task.status.value}")
            return self._follow(call, step, events)

    def spawn(self, inputs: Sequence[TaskInput]) -> list[Call[R]]:
        """Submit calls in batches and return them in order without waiting."""
        target = self._target()
        calls: list[Call[R]] = []
        for start in range(0, len(inputs), MAX_SUBMIT_BATCH):
            batch = list(inputs[start : start + MAX_SUBMIT_BATCH])
            request = SubmitTasksRequest(inputs=batch, **target)
            try:
                response, interrupted = uninterrupted(
                    lambda request=request: self.client.submit_tasks(
                        self.workspace, self.app, self.name, request
                    )
                )
            except KeyboardInterrupt:
                cancel_tasks(calls)
                raise
            except SdkError as exc:
                error = self._admission_error(exc)
                if calls:
                    raise MapSubmissionError(calls, len(inputs), error) from exc
                if error is exc:
                    raise
                raise error from exc
            calls.extend(self._call(task) for task in response.tasks)
            if interrupted is not None:
                cancel_tasks(calls)
                raise interrupted
        return calls

    def map(self, inputs: Sequence[TaskInput], *, return_exceptions: bool = False) -> Iterator[Any]:
        calls = self.spawn(inputs)
        finished = wait_in_order(calls)
        for n, call in enumerate(calls):
            try:
                result = next(finished)
            except KeyboardInterrupt:
                cancel_tasks(calls[n:])
                raise
            try:
                if isinstance(result, Exception):
                    raise result
                value = call._value(result)
            except Exception as exc:
                if not return_exceptions:
                    raise
                value = exc
            yield value

    def _target(self) -> dict[str, str]:
        named = {"release_id": self.release_id, "parent_task_id": parent_task_id()}
        return {name: value for name, value in named.items() if value is not None}

    def _call(self, task: TaskInfo) -> Call[R]:
        return Call(task.id, self.workspace, self.client, self.read)

    def _follow(
        self, call: Call[R], step: TerminalStep, events: Generator[TaskRunEvent, None, None]
    ) -> R:
        reporter = PendingProgressReporter(terminal=self.terminal, step=step)
        watcher = _QueuedTaskWatcher(call, step, reporter)
        try:
            watcher.start()
            try:
                task, result, cursor = self._read_run(events)
                if task is None or task.status not in TERMINAL_STATUSES:
                    for entry in call.logs(after=cursor, follow=True):
                        self._print_log(entry)
            finally:
                watcher.stop()
                events.close()
            if self.terminal is not None:
                self.terminal.flush_remote_output()
            if task is None or task.status not in TERMINAL_STATUSES:
                task = call._wait()
        except BaseException as exc:
            failures = self._cancel(call, step)
            if failures and not isinstance(exc, KeyboardInterrupt):
                msg = (
                    f"Connection ended; cancellation of task {call.id} "
                    f"could not be confirmed: {failures[0]}"
                )
                raise FunctionOperationError(msg) from exc
            raise
        reporter.update(call.id, None)
        summary = f"{call.id} {task.status.value}"
        if task.status is TaskStatus.succeeded:
            step.done(summary)
        else:
            step.update(summary)
        if result is not None and task.status is TaskStatus.succeeded:
            return call._decoded(result.value)
        return call._value(call._finished(task))

    def _cancel(self, call: Call[R], step: TerminalStep) -> list[Exception]:
        failures = cancel_tasks([call])
        outcome = "cancellation not confirmed" if failures else TaskStatus.cancelled.value
        step.update(f"{call.id} {outcome}")
        return failures

    def _read_run(
        self, events: Iterator[TaskRunEvent]
    ) -> tuple[TaskInfo | None, Payload | None, int]:
        task: TaskInfo | None = None
        result: Payload | None = None
        cursor = 0
        try:
            for event in events:
                if event.log is not None:
                    cursor = event.log.id
                    self._print_log(event.log)
                if event.task is not None:
                    task, result = event.task, event.result
        except Exception as exc:
            if not is_transient(exc):
                raise
        return task, result, cursor

    def _admission_error(self, exc: SdkError) -> SdkError:
        if isinstance(exc, ApiError) and exc.code is ErrorCode.not_found:
            return FunctionNotDeployedError(self.app, self.name, self.workspace)
        return exc

    def _print_log(self, entry: TaskLogEntry | LogEntry) -> None:
        if self.terminal is None:
            return
        data = entry.data if entry.data.endswith("\n") else entry.data + "\n"
        stream = "stdout" if entry.stream is LogStream.stdout else "stderr"
        self.terminal.remote_output(data, stream=stream)

    def _step(self) -> AbstractContextManager[TerminalStep]:
        if self.terminal is None:
            return nullcontext(TerminalStep(name="Task", terminal=Terminal(quiet=True)))
        return self.terminal.step("Task", "submitting")


@dataclass
class _QueuedTaskWatcher:
    call: Call[Any]
    step: TerminalStep
    reporter: PendingProgressReporter
    _stopped: threading.Event = field(default_factory=threading.Event)
    _thread: threading.Thread | None = None

    def start(self) -> None:
        context = copy_context()
        self._thread = threading.Thread(
            target=context.run, args=(self._watch,), name="lazycloud-task-watch", daemon=True
        )
        self._thread.start()

    def stop(self) -> None:
        self._stopped.set()
        if self._thread is not None:
            self._thread.join(timeout=self.call._client.timeout_seconds)

    def _watch(self) -> None:
        call = self.call
        status: TaskStatus | None = None
        while not self._stopped.wait(QUEUED_POLL_SECONDS):
            try:
                task = call._client.get_task(call._workspace, call._known_id)
            except Exception as exc:
                if not is_transient(exc):
                    return
            else:
                if task.status is not status:
                    status = task.status
                    self.step.update(f"{call.id} {status.value}")
                self.reporter.update(call.id, task.pending)
                if task.status is not TaskStatus.queued:
                    return


__all__ = ["FunctionCaller", "called_release", "map_arguments"]
