from __future__ import annotations

import signal
import threading
from collections.abc import Callable, Sequence
from dataclasses import dataclass
from types import FrameType
from typing import TYPE_CHECKING, Any, Never, TypeVar

from lazycloud.aio import CallerCancelledError, uncancelled

if TYPE_CHECKING:
    from lazycloud.clients.workloads import WorkloadsClient
    from lazycloud.session.task import Call

T = TypeVar("T")


Interruption = KeyboardInterrupt | CallerCancelledError


def uninterrupted(call: Callable[[], T]) -> tuple[T, Interruption | None]:
    held = _hold_sigint()
    if held is None:
        return uncancelled(call)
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
        _, again = uninterrupted(lambda: client.api.stop_container(client.workspace, container_id))
    except Exception as cleanup_error:
        raise interruption from cleanup_error
    raise again or interruption


def cancel_tasks(calls: Sequence[Call[Any]]) -> list[Exception]:
    failures: list[Exception] = []
    interrupted: Interruption | None = None
    for call in calls:
        try:
            _, again = uninterrupted(
                lambda call=call: call._client.cancel_task(call._workspace, call._known_id)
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


__all__ = ["Interruption", "cancel_tasks", "stop_interrupted_container", "uninterrupted"]
