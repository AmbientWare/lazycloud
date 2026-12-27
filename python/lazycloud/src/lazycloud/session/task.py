from __future__ import annotations

import math
import time
from collections.abc import Callable, Iterator, Mapping, Sequence
from dataclasses import dataclass, field
from typing import Any, Generic, TypeVar, cast
from uuid import UUID

from pydantic import JsonValue, ValidationError

from lazycloud._shared.errors import rejected_values
from lazycloud._shared.serialization import Reference, no_reference, to_json_value
from lazycloud._shared.task_context import current_task_id
from lazycloud.clients.api import ApiClient, ApiError, retry
from lazycloud.contracts.api import (
    ContainerLogEntry,
    ImageBuildLogEntry,
    LogEntry,
    Payload,
    TaskInput,
    TaskPendingProgress,
    TaskStatus,
)
from lazycloud.contracts.api import Task as TaskView
from lazycloud.control import api_client, require_workspace, resolve_control_client_config
from lazycloud.exceptions import (
    FunctionOperationError,
    RemoteTaskError,
    SdkError,
    TaskCancelledError,
    TaskNotFoundError,
    WorkspaceNotFoundError,
)
from lazycloud.progress import PendingProgressReporter, progress_observed
from lazycloud.terminal import Terminal

R = TypeVar("R")
T = TypeVar("T")

WAIT_SECONDS = 30
MAX_WAIT_BATCH = 1000
MAX_BUFFERED_RESULT_BYTES = 64 << 20
MAX_DEPENDENCIES = 100
PENDING_POLL_SECONDS = 1
TRANSIENT_BUDGET_SECONDS = 600.0
TERMINAL_STATUSES = frozenset({TaskStatus.succeeded, TaskStatus.failed, TaskStatus.cancelled})


@dataclass(frozen=True, slots=True)
class TaskResult(Generic[R]):
    """A task's state with its value; the value is None until it succeeds."""

    task: TaskView
    value: R

    @property
    def id(self) -> str:
        return str(self.task.id)

    @property
    def status(self) -> TaskStatus:
        return self.task.status

    @property
    def ok(self) -> bool:
        return self.task.status is TaskStatus.succeeded

    @property
    def error(self) -> str:
        """Why the task failed, or that it was cancelled; empty otherwise."""
        if self.task.status is TaskStatus.cancelled:
            return str(outcome_error(self.task))
        failure = self.task.failure
        if failure is None:
            return ""
        return f"{failure.type}: {failure.message}" if failure.type else failure.message

    @property
    def exit_code(self) -> int | None:
        """Always None: tasks fail with a typed failure rather than an exit code."""
        return None


@dataclass(frozen=True, slots=True)
class TaskLifecycleEvent:
    event: str
    data: dict[str, JsonValue]
    task: TaskView | None = None


@dataclass(frozen=True, slots=True)
class TaskSubscription:
    task_id: str
    events: tuple[TaskLifecycleEvent, ...]

    def __iter__(self) -> Iterator[TaskLifecycleEvent]:
        return iter(self.events)

    @property
    def latest(self) -> TaskLifecycleEvent | None:
        return self.events[-1] if self.events else None


@dataclass(slots=True)
class Task:
    """A submitted task, addressed by id within its workspace."""

    task_id: str
    workspace: str
    client: ApiClient

    @classmethod
    def from_id(cls, task_id: str, *, workspace: str | None = None) -> Task:
        """Reconnect to a task using the active profile and selected workspace."""
        config = resolve_control_client_config(workspace=workspace)
        return cls(task_id=task_id, workspace=require_workspace(config), client=api_client(config))

    @property
    def _id(self) -> UUID:
        try:
            return UUID(self.task_id)
        except ValueError:
            raise TaskNotFoundError(self.task_id) from None

    def get(self) -> TaskView:
        """The task's current state."""
        return self._read(lambda: self.client.get_task(self.workspace, self._id))

    def view(self) -> TaskView:
        return self.get()

    @property
    def pending_progress(self) -> TaskPendingProgress | None:
        """Why a queued task has not started; None once it runs."""
        return self.view().pending

    def result(
        self, *, wait: bool = False, timeout_seconds: float | None = None
    ) -> TaskResult[Payload | None]:
        """The task with its stored result payload, waiting for it to finish when `wait`."""
        if wait:
            return self.wait(timeout_seconds=timeout_seconds)
        return self._with_result(self.get())

    def wait(self, *, timeout_seconds: float | None = None) -> TaskResult[Payload | None]:
        """Hold until the task finishes and return it with its result payload.

        Raises TimeoutError when `timeout_seconds` passes first; the task keeps
        running.
        """
        return self._with_result(self.wait_view(timeout_seconds=timeout_seconds))

    def wait_view(self, *, timeout_seconds: float | None = None) -> TaskView:
        deadline = None if timeout_seconds is None else time.monotonic() + timeout_seconds
        reporter = PendingProgressReporter(terminal=Terminal(default_enabled=False))
        view: TaskView | None = None
        while True:
            hold = WAIT_SECONDS
            if progress_observed() and (view is None or view.status is TaskStatus.queued):
                hold = PENDING_POLL_SECONDS
            if deadline is not None:
                hold = min(hold, max(int(deadline - time.monotonic()), 0))
            view = self._read(
                lambda hold=hold: self.client.get_task(self.workspace, self._id, wait_seconds=hold)
            )
            reporter.update(self.task_id, view.pending)
            if view.status in TERMINAL_STATUSES:
                return view
            if deadline is not None and time.monotonic() >= deadline:
                msg = f"task {self.task_id} did not finish within {timeout_seconds} seconds"
                raise TimeoutError(msg)

    def outcome(self, view: TaskView) -> Any:
        """The decoded value of a finished task, or its failure raised locally."""
        return finished_value(self._with_result(view))

    def logs(self, *, limit: int = 100, cursor: str | int | None = None) -> list[LogEntry]:
        """Stored log entries: the last `limit`, or the first `limit` after `cursor`.

        An entry's `id` is the cursor for the entries that follow it.
        """
        if cursor is None:
            stream = self.client.stream_task_logs(self.workspace, self._id, tail=limit)
        else:
            stream = self.client.stream_task_logs(self.workspace, self._id, after=int(cursor))
        entries: list[LogEntry] = []
        for entry in stream:
            entries.append(entry)
            if len(entries) >= limit:
                break
        return entries

    def output(self, *, limit: int = 100, cursor: str | int | None = None) -> str:
        return "\n".join(entry.data for entry in self.logs(limit=limit, cursor=cursor))

    def subscribe(self) -> TaskSubscription:
        """The task's lifecycle so far: one `status` event with its current state."""
        view = self.get()
        event = TaskLifecycleEvent(
            event="status", data=cast(dict[str, JsonValue], view.model_dump(mode="json")), task=view
        )
        return TaskSubscription(task_id=self.task_id, events=(event,))

    def cancel(self) -> TaskView:
        return self._read(lambda: self.client.cancel_task(self.workspace, self._id))

    def follow_logs(self, emit: Callable[[LogEntry], None], *, after: int = 0) -> None:
        """Deliver log entries after `after` until the task finishes, resuming dropped streams."""
        for entry in follow_log_stream(
            lambda after: self.client.stream_task_logs(
                self.workspace, self._id, after=after, follow=True
            ),
            after=after,
        ):
            emit(entry)

    def _with_result(self, view: TaskView) -> TaskResult[Payload | None]:
        if view.status is not TaskStatus.succeeded:
            return TaskResult(view, None)
        payload = self._read(lambda: self.client.get_task_result(self.workspace, self._id))
        return TaskResult(view, payload)

    def _read(self, call: Callable[[], T]) -> T:
        return retry_transient(call, not_found=lambda: TaskNotFoundError(self.task_id))


def _unread(value: Any) -> Any:
    return value


def read_value(task_id: str, read: Callable[[Any], R], value: Any) -> R:
    """A finished task's JSON value as the type its caller expects."""
    try:
        return read(value)
    except ValidationError as exc:
        raise FunctionOperationError(
            f"task {task_id} succeeded, but its result is not the declared return type: "
            + rejected_values(exc)
        ) from exc


@dataclass(slots=True)
class FunctionCall(Generic[R]):
    """A spawned function task whose value can be collected later.

    Passed as an argument of another remote call, it arrives there as its
    value: the platform starts the dependent task after this one succeeds.
    """

    task: Task
    read: Callable[[Any], R] = field(default=_unread, repr=False)

    @property
    def task_id(self) -> str:
        return self.task.task_id

    def result(
        self, *, wait: bool = False, timeout_seconds: float | None = None
    ) -> TaskResult[R | None]:
        """The task with its decoded value, which is None unless it succeeded."""
        result = self.task.result(wait=wait, timeout_seconds=timeout_seconds)
        if not result.ok or result.value is None:
            return TaskResult(result.task, None)
        return TaskResult(result.task, read_value(self.task_id, self.read, result.value.value))

    def get(self, *, timeout_seconds: float | None = None) -> R:
        """The call's value; a failure raises RemoteTaskError."""
        view = self.task.wait_view(timeout_seconds=timeout_seconds)
        return read_value(self.task_id, self.read, self.task.outcome(view))

    def logs(self, *, limit: int = 100, cursor: str | int | None = None) -> list[LogEntry]:
        return self.task.logs(limit=limit, cursor=cursor)

    def output(self, *, limit: int = 100, cursor: str | int | None = None) -> str:
        return self.task.output(limit=limit, cursor=cursor)

    def subscribe(self) -> TaskSubscription:
        return self.task.subscribe()

    def cancel(self) -> TaskView:
        return self.task.cancel()

    def rerun(self) -> FunctionCall[R]:
        """Submit this call's input again, to the release it ran on.

        An ApiConnectionError leaves open whether the platform took it.
        """
        task = self.task
        try:
            view = task.client.rerun_task(task.workspace, task._id)
        except ApiError as exc:
            if exc.status_code == 404:
                raise TaskNotFoundError(task.task_id) from exc
            raise
        return FunctionCall(Task(str(view.id), task.workspace, task.client), self.read)

    @classmethod
    def gather(
        cls,
        *calls: FunctionCall[Any],
        timeout_seconds: float | None = None,
        return_exceptions: bool = False,
    ) -> list[Any]:
        """The calls' values in order; `timeout_seconds` bounds the whole wait."""
        results: list[Any] = []
        finished = wait_in_order([call.task for call in calls], timeout_seconds=timeout_seconds)
        for call in calls:
            try:
                result = next(finished)
            except Exception as exc:
                if not return_exceptions:
                    raise
                results.extend([exc] * (len(calls) - len(results)))
                break
            try:
                if isinstance(result, Exception):
                    raise result
                results.append(read_value(call.task_id, call.read, finished_value(result)))
            except Exception as exc:
                if not return_exceptions:
                    raise
                results.append(exc)
        return results


def task_input(
    args: tuple[Any, ...] | list[Any],
    kwargs: Mapping[str, Any],
    *,
    workspace: str,
    replace: Reference = no_reference,
) -> TaskInput:
    depends_on: dict[str, UUID] = {}

    def reference(value: object) -> JsonValue:
        if not isinstance(value, FunctionCall):
            return replace(value)
        if value.task.workspace != workspace:
            msg = (
                f"task {value.task_id} belongs to workspace {value.task.workspace}, not {workspace}"
            )
            raise ValueError(msg)
        depends_on.setdefault(value.task_id, UUID(value.task_id))
        return {"$task": value.task_id}

    arguments = to_json_value({"args": list(args), "kwargs": dict(kwargs)}, reference=reference)
    if len(depends_on) > MAX_DEPENDENCIES:
        raise ValueError(f"a call can depend on at most {MAX_DEPENDENCIES} other calls")
    if depends_on:
        return TaskInput(value=arguments, depends_on=list(depends_on.values()))
    return TaskInput(value=arguments)


def parent_task_id() -> UUID | None:
    try:
        return UUID(current_task_id())
    except ValueError:
        return None


EntryT = TypeVar("EntryT", bound=LogEntry | ContainerLogEntry | ImageBuildLogEntry)


def follow_log_stream(
    open_stream: Callable[[int], Iterator[EntryT]], *, after: int = 0
) -> Iterator[EntryT]:
    cursor = after
    entries: Iterator[EntryT] | None = None

    def next_entry() -> EntryT | None:
        nonlocal entries
        if entries is None:
            entries = open_stream(cursor)
        try:
            return next(entries, None)
        except Exception:
            entries = None
            raise

    while (entry := retry(next_entry, seconds=TRANSIENT_BUDGET_SECONDS)) is not None:
        cursor = entry.id
        yield entry


def retry_transient(
    call: Callable[[], T],
    *,
    not_found: Callable[[], Exception] | None = None,
    seconds: float = TRANSIENT_BUDGET_SECONDS,
) -> T:
    try:
        return retry(call, seconds=seconds)
    except ApiError as exc:
        if not_found is not None and exc.status_code == 404:
            raise not_found() from exc
        raise


def wait_in_order(
    tasks: Sequence[Task], *, timeout_seconds: float | None = None
) -> Iterator[TaskResult[Payload | None] | Exception]:
    deadline = None if timeout_seconds is None else time.monotonic() + timeout_seconds
    known: dict[int, TaskResult[Payload | None] | Exception] = {}
    unread: set[int] = set()
    buffered: dict[int, int] = {}
    waiting: dict[int, UUID] = {}
    for n, task in enumerate(tasks):
        try:
            waiting[n] = UUID(task.task_id)
        except ValueError:
            known[n] = TaskNotFoundError(task.task_id)
    for head, task in enumerate(tasks):
        reporter = PendingProgressReporter(terminal=Terminal(default_enabled=False))
        view: TaskView | None = None
        while head not in known:
            observed = progress_observed()
            queued = view is None or view.status is TaskStatus.queued
            hold = PENDING_POLL_SECONDS if observed and queued else WAIT_SECONDS
            if deadline is not None:
                hold = min(hold, max(math.ceil(deadline - time.monotonic()), 0))
            if observed and view is not None and queued:
                watched = _watch_head(task, hold, reporter)
            else:
                _wait_round(tasks, waiting, known, unread, buffered, hold)
                watched = None
                if observed and head not in known:
                    watched = _watch_head(task, 0, reporter)
            if isinstance(watched, Exception):
                known[head] = watched
                del waiting[head]
            elif watched is not None:
                view = watched
            if head not in known and deadline is not None and time.monotonic() >= deadline:
                for n in waiting:
                    known[n] = TimeoutError(
                        f"task {tasks[n].task_id} did not finish within {timeout_seconds} seconds"
                    )
                waiting.clear()
        if view is not None:
            reporter.update(task.task_id, None)
        result = known.pop(head)
        buffered.pop(head, None)
        if head in unread and isinstance(result, TaskResult):
            unread.discard(head)
            yield task._with_result(result.task)
        else:
            yield result


def _watch_head(
    task: Task, hold: int, reporter: PendingProgressReporter
) -> TaskView | TaskNotFoundError:
    try:
        view = task._read(lambda: task.client.get_task(task.workspace, task._id, wait_seconds=hold))
    except TaskNotFoundError as exc:
        return exc
    reporter.update(task.task_id, view.pending)
    return view


def _wait_round(
    tasks: Sequence[Task],
    waiting: dict[int, UUID],
    known: dict[int, TaskResult[Payload | None] | Exception],
    unread: set[int],
    buffered: dict[int, int],
    hold: int,
) -> None:
    sessions: dict[tuple[int, str], dict[UUID, list[int]]] = {}
    for n, task_id in waiting.items():
        task = tasks[n]
        sessions.setdefault((id(task.client), task.workspace), {}).setdefault(task_id, []).append(n)
    batches: list[dict[UUID, list[int]]] = []
    for ids in sessions.values():
        items = list(ids.items())
        for start in range(0, len(items), MAX_WAIT_BATCH):
            batches.append(dict(items[start : start + MAX_WAIT_BATCH]))
    for batch in batches[1:]:
        if sum(buffered.values()) >= MAX_BUFFERED_RESULT_BYTES:
            break
        _read_batch(tasks, batch, 0, waiting, known, unread, buffered)
    first = batches[0]
    if sum(buffered.values()) >= MAX_BUFFERED_RESULT_BYTES:
        earliest = next(iter(first))
        first = {earliest: first[earliest]}
    _read_batch(tasks, first, hold, waiting, known, unread, buffered)


def _read_batch(
    tasks: Sequence[Task],
    batch: dict[UUID, list[int]],
    wait: int,
    waiting: dict[int, UUID],
    known: dict[int, TaskResult[Payload | None] | Exception],
    unread: set[int],
    buffered: dict[int, int],
) -> None:
    first = tasks[next(iter(batch.values()))[0]]
    ids = list(batch)
    response = retry_transient(
        lambda: first.client.wait_tasks(first.workspace, ids, wait_seconds=wait),
        not_found=lambda: WorkspaceNotFoundError(first.workspace),
    )
    for task_id in response.missing_task_ids:
        for n in batch[task_id]:
            known[n] = TaskNotFoundError(str(task_id))
            del waiting[n]
    for finished in response.tasks:
        for n in batch[finished.task.id]:
            known[n] = TaskResult(finished.task, finished.result)
            if finished.result is not None:
                buffered[n] = len(finished.result.model_dump_json())
            if finished.result_omitted:
                unread.add(n)
            del waiting[n]


def finished_value(result: TaskResult[Payload | None]) -> Any:
    if (error := outcome_error(result.task)) is not None:
        raise error
    if result.value is None:
        raise FunctionOperationError(f"task {result.id} succeeded, but its result was not read")
    return result.value.value


def outcome_error(view: TaskView) -> SdkError | None:
    task_id = str(view.id)
    match view.status:
        case TaskStatus.succeeded:
            return None
        case TaskStatus.cancelled:
            return TaskCancelledError(task_id)
        case TaskStatus.failed:
            failure = view.failure
            return RemoteTaskError(
                task_id,
                kind=failure.kind.value if failure else "system",
                type=failure.type if failure else None,
                message=failure.message if failure else "no failure was recorded",
                traceback=failure.traceback if failure else None,
            )
        case TaskStatus.queued | TaskStatus.running:
            return FunctionOperationError(
                f"task {task_id} has not finished: it is {view.status.value}"
            )


__all__ = [
    "TERMINAL_STATUSES",
    "TRANSIENT_BUDGET_SECONDS",
    "FunctionCall",
    "Task",
    "TaskLifecycleEvent",
    "TaskResult",
    "TaskSubscription",
    "finished_value",
    "follow_log_stream",
    "outcome_error",
    "parent_task_id",
    "retry_transient",
    "task_input",
    "wait_in_order",
]
