from __future__ import annotations

import math
import time
from collections.abc import Callable, Iterator, Mapping, Sequence
from dataclasses import dataclass, field
from typing import Any, Generic, Literal, NamedTuple, TypeVar, cast, overload
from uuid import UUID

from pydantic import JsonValue, ValidationError

from lazycloud._shared.errors import rejected_values
from lazycloud._shared.serialization import Reference, no_reference, to_json_value
from lazycloud._shared.task_context import current_task_id
from lazycloud.clients.api import ApiClient, retry
from lazycloud.contracts.api import Payload, TaskInput
from lazycloud.control import api_client, require_workspace, resolve_control_client_config
from lazycloud.exceptions import (
    ApiError,
    FunctionOperationError,
    RemoteTaskError,
    SdkError,
    TaskCancelledError,
    TaskNotFoundError,
    WorkspaceNotFoundError,
)
from lazycloud.progress import PendingProgressReporter, progress_observed
from lazycloud.results import FailureKind, LogEntry, TaskInfo, TaskStatus
from lazycloud.session.logs import read_logs
from lazycloud.terminal import Terminal

R = TypeVar("R")
T = TypeVar("T")

WAIT_SECONDS = 30
MAX_WAIT_BATCH = 1000
MAX_BUFFERED_RESULT_BYTES = 64 << 20
MAX_DEPENDENCIES = 100
PENDING_POLL_SECONDS = 1
OUTPUT_ENTRIES = 100
TRANSIENT_BUDGET_SECONDS = 600.0
TERMINAL_STATUSES = frozenset({TaskStatus.succeeded, TaskStatus.failed, TaskStatus.cancelled})


@dataclass(frozen=True, slots=True)
class TaskResult(Generic[R]):
    """A task as it was read, with its value once it succeeded.

    `error` is why there is no value: a RemoteTaskError, a TaskCancelledError, or a
    FunctionOperationError while the task has not finished. It is None when the task
    succeeded.
    """

    task: TaskInfo
    value: R | None
    error: SdkError | None


class FinishedTask(NamedTuple):
    task: TaskInfo
    payload: Payload | None


def _unread(value: Any) -> Any:
    return value


@dataclass(slots=True, eq=False)
class Call(Generic[R]):
    """A submitted task whose value has type R.

    Given as an argument of another remote call, it arrives there as its value:
    the platform starts the other task after this one succeeds.
    """

    id: str
    _workspace: str = field(repr=False)
    _client: ApiClient = field(repr=False)
    _read: Callable[[Any], R] = field(default=_unread, repr=False)

    def info(self) -> TaskInfo:
        """The task's current state."""
        return self._ask(lambda: self._client.get_task(self._workspace, self._uuid))

    def get(self, timeout: float | None = None) -> R:
        """Wait for the call to finish and return its value.

        A failed task raises RemoteTaskError, and one that was cancelled
        TaskCancelledError. TimeoutError means `timeout` seconds passed first; the
        task keeps running.
        """
        finished = self._finished(self._wait(timeout))
        return self._value(finished)

    def wait(self, timeout: float | None = None) -> TaskResult[R]:
        """Wait for the call to finish and return the task with its value or its error.

        TimeoutError means `timeout` seconds passed first; the task keeps running.
        """
        return self._result(self._wait(timeout))

    def result(self) -> TaskResult[R]:
        """The task as it is now, without waiting for it to finish."""
        return self._result(self.info())

    def logs(
        self, tail: int | None = None, *, after: int = 0, follow: bool = False
    ) -> Iterator[LogEntry]:
        """What the task logged: all that is stored, or the last `tail` entries.

        `after` is the id of the last entry already read. With `follow` the
        entries keep coming until the task finishes.
        """
        try:
            yield from read_logs(
                lambda after, tail: self._client.stream_task_logs(
                    self._workspace, self._uuid, after=after, tail=tail, follow=follow
                ),
                tail=tail,
                after=after,
            )
        except ApiError as exc:
            if exc.status_code == 404:
                raise TaskNotFoundError(self.id) from exc
            raise

    def output(self) -> str:
        """The end of what the task printed: its last 100 log entries."""
        return "\n".join(entry.data.removesuffix("\n") for entry in self.logs(OUTPUT_ENTRIES))

    def cancel(self) -> TaskInfo:
        """Stop the task if it has not finished."""
        return self._ask(lambda: self._client.cancel_task(self._workspace, self._uuid))

    def rerun(self) -> Call[R]:
        """Submit this call's input again, to the release it ran on.

        An ApiConnectionError leaves open whether the platform took it.
        """
        try:
            task = self._client.rerun_task(self._workspace, self._uuid)
        except ApiError as exc:
            if exc.status_code == 404:
                raise TaskNotFoundError(self.id) from exc
            raise
        return Call(str(task.id), self._workspace, self._client, self._read)

    @property
    def _uuid(self) -> UUID:
        try:
            return UUID(self.id)
        except ValueError:
            raise TaskNotFoundError(self.id) from None

    def _wait(self, timeout: float | None = None) -> TaskInfo:
        deadline = None if timeout is None else time.monotonic() + timeout
        reporter = PendingProgressReporter(terminal=Terminal(default_enabled=False))
        task: TaskInfo | None = None
        while True:
            hold = WAIT_SECONDS
            if progress_observed() and (task is None or task.status is TaskStatus.queued):
                hold = PENDING_POLL_SECONDS
            if deadline is not None:
                hold = min(hold, max(int(deadline - time.monotonic()), 0))
            task = self._ask(
                lambda hold=hold: self._client.get_task(
                    self._workspace, self._uuid, wait_seconds=hold
                )
            )
            reporter.update(self.id, task.pending)
            if task.status in TERMINAL_STATUSES:
                return task
            if deadline is not None and time.monotonic() >= deadline:
                raise TimeoutError(f"task {self.id} did not finish within {timeout} seconds")

    def _finished(self, task: TaskInfo) -> FinishedTask:
        if task.status is not TaskStatus.succeeded:
            return FinishedTask(task, None)
        payload = self._ask(lambda: self._client.get_task_result(self._workspace, self._uuid))
        return FinishedTask(task, payload)

    def _result(self, task: TaskInfo) -> TaskResult[R]:
        if (error := outcome_error(task)) is not None:
            return TaskResult(task, None, error)
        return TaskResult(task, self._value(self._finished(task)), None)

    def _value(self, finished: FinishedTask) -> R:
        if (error := outcome_error(finished.task)) is not None:
            raise error
        if finished.payload is None:
            raise FunctionOperationError(f"task {self.id} succeeded, but its result was not read")
        return self._decoded(finished.payload.value)

    def _decoded(self, value: Any) -> R:
        try:
            return self._read(value)
        except ValidationError as exc:
            raise FunctionOperationError(
                f"task {self.id} succeeded, but its result is not the declared return type: "
                + rejected_values(exc)
            ) from exc

    def _ask(self, request: Callable[[], T]) -> T:
        return retry_transient(request, not_found=lambda: TaskNotFoundError(self.id))


Task = Call[Any]
"""A submitted task whose value is read as plain JSON."""


def task_from_id(id: str, *, workspace: str | None = None) -> Task:
    """Reconnect to a task by its id."""
    config = resolve_control_client_config(workspace=workspace)
    return Call(id, require_workspace(config), api_client(config))


@overload
def gather(
    *calls: Call[R], timeout: float | None = None, return_exceptions: Literal[False] = False
) -> list[R]: ...


@overload
def gather(
    *calls: Call[R], timeout: float | None = None, return_exceptions: bool
) -> list[R | Exception]: ...


def gather(
    *calls: Call[Any], timeout: float | None = None, return_exceptions: bool = False
) -> list[Any]:
    """The calls' values in order; `timeout` bounds the whole wait, in seconds.

    The first call that failed raises its error, or, with `return_exceptions`,
    every error stands in its call's place.
    """
    results: list[Any] = []
    finished = wait_in_order(calls, timeout=timeout)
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
            results.append(call._value(result))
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
        if not isinstance(value, Call):
            return replace(value)
        call = cast("Task", value)
        if call._workspace != workspace:
            raise ValueError(
                f"task {call.id} belongs to workspace {call._workspace}, not {workspace}"
            )
        depends_on.setdefault(call.id, call._uuid)
        return {"$task": call.id}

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
    calls: Sequence[Task], *, timeout: float | None = None
) -> Iterator[FinishedTask | Exception]:
    deadline = None if timeout is None else time.monotonic() + timeout
    known: dict[int, FinishedTask | Exception] = {}
    unread: set[int] = set()
    buffered: dict[int, int] = {}
    waiting: dict[int, UUID] = {}
    for n, call in enumerate(calls):
        try:
            waiting[n] = UUID(call.id)
        except ValueError:
            known[n] = TaskNotFoundError(call.id)
    for head, call in enumerate(calls):
        reporter = PendingProgressReporter(terminal=Terminal(default_enabled=False))
        view: TaskInfo | None = None
        while head not in known:
            observed = progress_observed()
            queued = view is None or view.status is TaskStatus.queued
            hold = PENDING_POLL_SECONDS if observed and queued else WAIT_SECONDS
            if deadline is not None:
                hold = min(hold, max(math.ceil(deadline - time.monotonic()), 0))
            if observed and view is not None and queued:
                watched = _watch_head(call, hold, reporter)
            else:
                _wait_round(calls, waiting, known, unread, buffered, hold)
                watched = None
                if observed and head not in known:
                    watched = _watch_head(call, 0, reporter)
            if isinstance(watched, Exception):
                known[head] = watched
                del waiting[head]
            elif watched is not None:
                view = watched
            if head not in known and deadline is not None and time.monotonic() >= deadline:
                for n in waiting:
                    known[n] = TimeoutError(
                        f"task {calls[n].id} did not finish within {timeout} seconds"
                    )
                waiting.clear()
        if view is not None:
            reporter.update(call.id, None)
        result = known.pop(head)
        buffered.pop(head, None)
        if head in unread and isinstance(result, FinishedTask):
            unread.discard(head)
            yield call._finished(result.task)
        else:
            yield result


def _watch_head(
    call: Task, hold: int, reporter: PendingProgressReporter
) -> TaskInfo | TaskNotFoundError:
    try:
        view = call._ask(
            lambda: call._client.get_task(call._workspace, call._uuid, wait_seconds=hold)
        )
    except TaskNotFoundError as exc:
        return exc
    reporter.update(call.id, view.pending)
    return view


def _wait_round(
    calls: Sequence[Task],
    waiting: dict[int, UUID],
    known: dict[int, FinishedTask | Exception],
    unread: set[int],
    buffered: dict[int, int],
    hold: int,
) -> None:
    sessions: dict[tuple[int, str], dict[UUID, list[int]]] = {}
    for n, task_id in waiting.items():
        call = calls[n]
        sessions.setdefault((id(call._client), call._workspace), {}).setdefault(task_id, []).append(
            n
        )
    batches: list[dict[UUID, list[int]]] = []
    for ids in sessions.values():
        items = list(ids.items())
        for start in range(0, len(items), MAX_WAIT_BATCH):
            batches.append(dict(items[start : start + MAX_WAIT_BATCH]))
    for batch in batches[1:]:
        if sum(buffered.values()) >= MAX_BUFFERED_RESULT_BYTES:
            break
        _read_batch(calls, batch, 0, waiting, known, unread, buffered)
    first = batches[0]
    if sum(buffered.values()) >= MAX_BUFFERED_RESULT_BYTES:
        earliest = next(iter(first))
        first = {earliest: first[earliest]}
    _read_batch(calls, first, hold, waiting, known, unread, buffered)


def _read_batch(
    calls: Sequence[Task],
    batch: dict[UUID, list[int]],
    wait: int,
    waiting: dict[int, UUID],
    known: dict[int, FinishedTask | Exception],
    unread: set[int],
    buffered: dict[int, int],
) -> None:
    first = calls[next(iter(batch.values()))[0]]
    ids = list(batch)
    response = retry_transient(
        lambda: first._client.wait_tasks(first._workspace, ids, wait_seconds=wait),
        not_found=lambda: WorkspaceNotFoundError(first._workspace),
    )
    for task_id in response.missing_task_ids:
        for n in batch[task_id]:
            known[n] = TaskNotFoundError(str(task_id))
            del waiting[n]
    for finished in response.tasks:
        for n in batch[finished.task.id]:
            known[n] = FinishedTask(finished.task, finished.result)
            if finished.result is not None:
                buffered[n] = len(finished.result.model_dump_json())
            if finished.result_omitted:
                unread.add(n)
            del waiting[n]


def outcome_error(task: TaskInfo) -> SdkError | None:
    task_id = str(task.id)
    match task.status:
        case TaskStatus.succeeded:
            return None
        case TaskStatus.cancelled:
            return TaskCancelledError(task_id)
        case TaskStatus.failed:
            failure = task.failure
            return RemoteTaskError(
                task_id,
                kind=failure.kind if failure else FailureKind.system,
                type=failure.type if failure else None,
                message=failure.message if failure else "no failure was recorded",
                traceback=failure.traceback if failure else None,
            )
        case TaskStatus.queued | TaskStatus.running:
            return FunctionOperationError(
                f"task {task_id} has not finished: it is {task.status.value}"
            )


__all__ = [
    "TERMINAL_STATUSES",
    "TRANSIENT_BUDGET_SECONDS",
    "Call",
    "FinishedTask",
    "Task",
    "TaskResult",
    "gather",
    "outcome_error",
    "parent_task_id",
    "retry_transient",
    "task_from_id",
    "task_input",
    "wait_in_order",
]
