from __future__ import annotations

import threading
from collections.abc import Callable, Generator, Iterator, Mapping, Sequence
from contextlib import AbstractContextManager, nullcontext
from contextvars import copy_context
from dataclasses import dataclass, field
from typing import TYPE_CHECKING, Any, Generic, TypeVar
from uuid import UUID

from lazycloud._shared.serialization import Reference, is_list, is_tuple, no_reference
from lazycloud._terminal.formatting import short_id
from lazycloud.clients.api import ApiClient, ApiError, is_transient
from lazycloud.contracts.api import (
    ErrorCode,
    LogEntry,
    Payload,
    RunTaskRequest,
    Stream,
    SubmitTasksRequest,
    TaskInput,
    TaskRunEvent,
    TaskStatus,
)
from lazycloud.contracts.api import Task as TaskView
from lazycloud.env import is_local
from lazycloud.exceptions import (
    FunctionNotDeployedError,
    FunctionOperationError,
    MapSubmissionError,
    SdkError,
)
from lazycloud.progress import PendingProgressReporter
from lazycloud.session.interrupts import cancel_tasks, uninterrupted
from lazycloud.session.task import (
    TERMINAL_STATUSES,
    FunctionCall,
    Task,
    finished_value,
    parent_task_id,
    read_value,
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
    prepare: Callable[[], UUID],
) -> UUID | None:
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
        app=workload._app_slug,
        workspace=workspace,
        client=client,
    )
    return UUID(preview.preview_id) if preview is not None else prepare()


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
    read: Callable[[Any], R]
    release_id: UUID | None = None
    terminal: Terminal | None = None
    replace: Reference = no_reference

    def input(self, args: tuple[Any, ...], kwargs: Mapping[str, Any]) -> TaskInput:
        return task_input(args, kwargs, workspace=self.workspace, replace=self.replace)

    def run(self, call: TaskInput) -> R:
        """Run one call and return its value. Ctrl-C or a connection that stays lost cancels it."""
        request = RunTaskRequest(input=call, **self._target())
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
            task = Task(str(admitted.task.id), self.workspace, self.client)
            if interrupted is not None:
                events.close()
                self._cancel(task, step)
                raise interrupted
            step.update(f"{short_id(task.task_id)} {admitted.task.status.value}")
            return read_value(task.task_id, self.read, self._follow(task, step, events))

    def spawn(self, calls: Sequence[TaskInput]) -> list[FunctionCall[R]]:
        """Submit calls in batches and return them in order without waiting."""
        target = self._target()
        tasks: list[Task] = []
        for start in range(0, len(calls), MAX_SUBMIT_BATCH):
            batch = list(calls[start : start + MAX_SUBMIT_BATCH])
            request = SubmitTasksRequest(inputs=batch, **target)
            try:
                response, interrupted = uninterrupted(
                    lambda request=request: self.client.submit_tasks(
                        self.workspace, self.app, self.name, request
                    )
                )
            except KeyboardInterrupt:
                cancel_tasks(tasks)
                raise
            except SdkError as exc:
                error = self._admission_error(exc)
                if not tasks:
                    raise error from exc
                raise MapSubmissionError(self._calls(tasks), len(calls), error) from exc
            tasks.extend(Task(str(item.id), self.workspace, self.client) for item in response.tasks)
            if interrupted is not None:
                cancel_tasks(tasks)
                raise interrupted
        return self._calls(tasks)

    def map(self, calls: Sequence[TaskInput], *, return_exceptions: bool = False) -> Iterator[Any]:
        tasks = [call.task for call in self.spawn(calls)]
        finished = wait_in_order(tasks)
        for n in range(len(tasks)):
            try:
                result = next(finished)
            except KeyboardInterrupt:
                cancel_tasks(tasks[n:])
                raise
            try:
                if isinstance(result, Exception):
                    raise result
                value = read_value(result.id, self.read, finished_value(result))
            except Exception as exc:
                if not return_exceptions:
                    raise
                value = exc
            yield value

    def _target(self) -> dict[str, UUID]:
        named = {"release_id": self.release_id, "parent_task_id": parent_task_id()}
        return {name: value for name, value in named.items() if value is not None}

    def _calls(self, tasks: Sequence[Task]) -> list[FunctionCall[R]]:
        return [FunctionCall(task, self.read) for task in tasks]

    def _follow(
        self, task: Task, step: TerminalStep, events: Generator[TaskRunEvent, None, None]
    ) -> Any:
        reporter = PendingProgressReporter(terminal=self.terminal, step=step)
        watcher = _QueuedTaskWatcher(task, step, reporter)
        try:
            watcher.start()
            try:
                view, result, cursor = self._read_run(events)
                if view is None or view.status not in TERMINAL_STATUSES:
                    task.follow_logs(self._print_log, after=cursor)
            finally:
                watcher.stop()
                events.close()
            if self.terminal is not None:
                self.terminal.flush_remote_output()
            if view is None or view.status not in TERMINAL_STATUSES:
                view = task.wait_view()
        except BaseException as exc:
            failures = self._cancel(task, step)
            if failures and not isinstance(exc, KeyboardInterrupt):
                msg = (
                    f"Connection ended; cancellation of task {task.task_id} "
                    f"could not be confirmed: {failures[0]}"
                )
                raise FunctionOperationError(msg) from exc
            raise
        reporter.update(task.task_id, None)
        step.update(f"{short_id(task.task_id)} {view.status.value}")
        if result is not None and view.status is TaskStatus.succeeded:
            return result.value
        return task.outcome(view)

    def _cancel(self, task: Task, step: TerminalStep) -> list[Exception]:
        failures = cancel_tasks([task])
        outcome = "cancellation not confirmed" if failures else TaskStatus.cancelled.value
        step.update(f"{short_id(task.task_id)} {outcome}")
        return failures

    def _read_run(
        self, events: Iterator[TaskRunEvent]
    ) -> tuple[TaskView | None, Payload | None, int]:
        view: TaskView | None = None
        result: Payload | None = None
        cursor = 0
        try:
            for event in events:
                if event.log is not None:
                    cursor = event.log.id
                    self._print_log(event.log)
                if event.task is not None:
                    view, result = event.task, event.result
        except Exception as exc:
            if not is_transient(exc):
                raise
        return view, result, cursor

    def _admission_error(self, exc: SdkError) -> SdkError:
        if isinstance(exc, ApiError) and exc.code is ErrorCode.not_found:
            return FunctionNotDeployedError(self.app, self.name, self.workspace)
        return exc

    def _print_log(self, entry: LogEntry) -> None:
        if self.terminal is None:
            return
        data = entry.data if entry.data.endswith("\n") else entry.data + "\n"
        stream = "stdout" if entry.stream is Stream.stdout else "stderr"
        self.terminal.remote_output(data, stream=stream)

    def _step(self) -> AbstractContextManager[TerminalStep]:
        if self.terminal is None:
            return nullcontext(TerminalStep(name="Task", terminal=Terminal(quiet=True)))
        return self.terminal.step("Task", "submitting")


@dataclass
class _QueuedTaskWatcher:
    task: Task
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
            self._thread.join(timeout=self.task.client.timeout_seconds)

    def _watch(self) -> None:
        task_id = UUID(self.task.task_id)
        status: TaskStatus | None = None
        while not self._stopped.wait(QUEUED_POLL_SECONDS):
            try:
                view = self.task.client.get_task(self.task.workspace, task_id)
            except Exception as exc:
                if not is_transient(exc):
                    return
            else:
                if view.status is not status:
                    status = view.status
                    self.step.update(f"{short_id(self.task.task_id)} {status.value}")
                self.reporter.update(self.task.task_id, view.pending)
                if view.status is not TaskStatus.queued:
                    return


__all__ = ["FunctionCaller", "called_release", "map_arguments"]
