from __future__ import annotations

import signal
import threading
from collections.abc import Callable, Sequence
from dataclasses import dataclass
from types import FrameType
from typing import TYPE_CHECKING, TypeVar
from uuid import UUID

from typing_extensions import Never

if TYPE_CHECKING:
    from lazycloud.clients.workloads import WorkloadsClient
    from lazycloud.session.task import Task

T = TypeVar("T")


def uninterrupted(call: Callable[[], T]) -> tuple[T, KeyboardInterrupt | None]:
    held = _hold_sigint()
    if held is None:
        return call(), None
    try:
        value = call()
    except Exception as error:
        interrupt = held.release_and_replay()
        if interrupt is None:
            raise
        raise interrupt from error
    except BaseException:
        held.release()
        raise
    return value, held.release_and_replay()


@dataclass(slots=True)
class _HeldSigint:
    previous: Callable[[int, FrameType | None], object]
    received: bool = False

    def hold(self, signum: int, frame: FrameType | None) -> None:
        del signum, frame
        self.received = True

    def release(self) -> None:
        signal.signal(signal.SIGINT, self.previous)

    def release_and_replay(self) -> KeyboardInterrupt | None:
        self.release()
        if not self.received:
            return None
        try:
            self.previous(signal.SIGINT, None)
        except KeyboardInterrupt as exc:
            return exc
        return None


def _hold_sigint() -> _HeldSigint | None:
    if threading.current_thread() is not threading.main_thread():
        return None
    previous = signal.getsignal(signal.SIGINT)
    if not callable(previous):
        return None
    held = _HeldSigint(previous)
    signal.signal(signal.SIGINT, held.hold)
    return held


def stop_interrupted_container(
    client: WorkloadsClient, container_id: str, interruption: BaseException
) -> Never:
    try:
        _, again = uninterrupted(
            lambda: client.api.stop_container(client.workspace, UUID(container_id))
        )
    except Exception as cleanup_error:
        raise interruption from cleanup_error
    raise again or interruption


def cancel_tasks(tasks: Sequence[Task]) -> list[Exception]:
    failures: list[Exception] = []
    interrupted: KeyboardInterrupt | None = None
    for task in tasks:
        try:
            _, again = uninterrupted(
                lambda task=task: task.client.cancel_task(task.workspace, UUID(task.task_id))
            )
        except KeyboardInterrupt as exc:
            interrupted = interrupted or exc
            if isinstance(exc.__cause__, Exception):
                failures.append(exc.__cause__)
            continue
        except Exception as exc:
            failures.append(exc)
            continue
        interrupted = interrupted or again
    if interrupted is not None:
        raise interrupted
    return failures


__all__ = ["cancel_tasks", "stop_interrupted_container", "uninterrupted"]
