from __future__ import annotations

import stat
import threading
from collections.abc import Callable, Iterable
from concurrent.futures import ThreadPoolExecutor
from dataclasses import dataclass, field
from pathlib import Path
from uuid import UUID

from watchdog.events import FileSystemEvent, FileSystemEventHandler
from watchdog.observers import Observer
from watchdog.observers.api import BaseObserver

from lazycloud.clients.workloads import WorkloadsClient
from lazycloud.exceptions import SdkError
from lazycloud.session.task import retry_transient
from lazycloud.source_sync import (
    SOURCE_IGNORE_FILE_WRITTEN_NOTICE,
    collect_source_files,
    ensure_source_ignore_file,
)
from lazycloud.terminal import Terminal

DEFAULT_SYNC_DEBOUNCE_SECONDS = 0.1
SYNC_CONCURRENCY = 8


class WorkspaceSyncError(SdkError):
    pass


@dataclass(frozen=True, slots=True)
class FileState:
    size: int
    mtime_ns: int
    mode: int


@dataclass(slots=True)
class ContainerWorkspaceSyncer:
    container_id: str
    local_dir: str
    client: WorkloadsClient
    terminal: Terminal | None = None
    debounce_seconds: float = DEFAULT_SYNC_DEBOUNCE_SECONDS
    _stop_event: threading.Event = field(default_factory=threading.Event, init=False, repr=False)
    _wake: threading.Event = field(default_factory=threading.Event, init=False, repr=False)
    _thread: threading.Thread | None = field(default=None, init=False, repr=False)
    _snapshot: dict[str, FileState] | None = field(default=None, init=False, repr=False)
    _failure: Exception | None = field(default=None, init=False, repr=False)

    @property
    def root(self) -> Path:
        return Path(self.local_dir).expanduser().resolve()

    def sync_once(self) -> None:
        if ensure_source_ignore_file(self.root):
            self._detail(SOURCE_IGNORE_FILE_WRITTEN_NOTICE)
        snapshot = snapshot_files(self.root)
        self._apply(sorted(snapshot), [])
        self._snapshot = snapshot
        self._detail(f"Synced {len(snapshot)} files")

    def start(self) -> None:
        if self._thread is not None:
            return
        snapshot = self._snapshot if self._snapshot is not None else snapshot_files(self.root)
        observer = watch_files(self.root, self._wake)
        self._thread = threading.Thread(
            target=self._run, args=(observer, snapshot), name="workspace-sync", daemon=True
        )
        self._thread.start()

    def stop(self) -> None:
        self._stop_event.set()
        self._wake.set()
        if self._thread is not None:
            self._thread.join()

    def raise_if_failed(self) -> None:
        if self._failure is not None:
            raise WorkspaceSyncError(f"directory sync failed: {self._failure}") from self._failure

    def _run(self, observer: BaseObserver, snapshot: dict[str, FileState]) -> None:
        try:
            sync_changes(
                observer,
                lambda: snapshot_files(self.root),
                snapshot,
                wake=self._wake,
                stop=self._stop_event,
                debounce_seconds=self.debounce_seconds,
                apply=self._apply,
                detail=self._detail,
            )
        except Exception as exc:
            self._failure = exc

    def _apply(self, changed: list[str], removed: list[str]) -> bool:
        container = UUID(self.container_id)
        root = self.root

        def write(relative: str) -> None:
            path = root / relative
            if not path.resolve().is_relative_to(root):
                raise WorkspaceSyncError(f"source file escapes the directory: {relative}")
            try:
                content = path.read_bytes()
                mode = path.stat().st_mode & 0o777
            except FileNotFoundError:
                return
            retry_transient(
                lambda: self.client.upload_file(container, relative, content, mode=mode),
                not_found=lambda: WorkspaceSyncError(f"container {container} is not running"),
            )

        def delete(relative: str) -> None:
            retry_transient(
                lambda: self.client.delete_file(container, relative),
                not_found=lambda: WorkspaceSyncError(f"container {container} is not running"),
            )

        with ThreadPoolExecutor(max_workers=SYNC_CONCURRENCY) as pool:
            for result in [
                *(pool.submit(delete, relative) for relative in removed),
                *(pool.submit(write, relative) for relative in changed),
            ]:
                result.result()
        return True

    def _detail(self, message: str) -> None:
        if self.terminal is not None:
            self.terminal.detail(message)


class FileChanges(FileSystemEventHandler):
    def __init__(self, wake: threading.Event) -> None:
        self.wake = wake

    def on_any_event(self, event: FileSystemEvent) -> None:
        if event.event_type in {"created", "modified", "deleted", "moved"}:
            self.wake.set()


def watch_files(root: Path, wake: threading.Event) -> BaseObserver:
    observer = Observer()
    observer.schedule(FileChanges(wake), str(root), recursive=True)
    observer.start()
    return observer


def watch_directories(
    observer: BaseObserver, directories: Iterable[Path], wake: threading.Event
) -> None:
    """Also wake on changes to files directly in `directories`; watching one twice is harmless."""
    watched = {emitter.watch.path for emitter in observer.emitters}
    for directory in directories:
        if str(directory) not in watched:
            observer.schedule(FileChanges(wake), str(directory))


def sync_changes(
    observer: BaseObserver,
    current_files: Callable[[], dict[str, FileState]],
    snapshot: dict[str, FileState],
    *,
    wake: threading.Event,
    stop: threading.Event,
    debounce_seconds: float,
    apply: Callable[[list[str], list[str]], bool],
    detail: Callable[[str], None],
) -> None:
    """Hand each change since `snapshot` to `apply`, changed files and removed ones.

    A change `apply` returns False for comes back with the next one.
    """
    try:
        while not stop.is_set():
            if not wake.wait(0.5):
                continue
            if stop.wait(debounce_seconds):
                return
            wake.clear()
            current = current_files()
            removed = sorted(set(snapshot) - set(current))
            changed = sorted(p for p, state in current.items() if snapshot.get(p) != state)
            if not removed and not changed:
                continue
            if not apply(changed, removed):
                continue
            snapshot = current
            detail(f"Synced {len(changed)} changed, {len(removed)} removed")
    finally:
        observer.stop()
        observer.join()


def snapshot_files(root: Path) -> dict[str, FileState]:
    return {
        path.relative_to(root).as_posix(): state
        for path in collect_source_files(root)
        if (state := _file_state(path)) is not None
    }


def snapshot_inputs(inputs: Iterable[Path]) -> dict[Path, FileState]:
    """The state of each file named, and of the files directly in each directory named."""
    paths: set[Path] = set()
    for path in inputs:
        if path.is_dir():
            paths.update(path.iterdir())
        else:
            paths.add(path)
    return {path: state for path in paths if (state := _file_state(path)) is not None}


def _file_state(path: Path) -> FileState | None:
    try:
        found = path.stat()
    except FileNotFoundError:
        return None
    if not stat.S_ISREG(found.st_mode):
        return None
    return FileState(size=found.st_size, mtime_ns=found.st_mtime_ns, mode=found.st_mode & 0o777)


__all__ = [
    "ContainerWorkspaceSyncer",
    "FileState",
    "WorkspaceSyncError",
    "snapshot_files",
    "snapshot_inputs",
    "sync_changes",
    "watch_directories",
    "watch_files",
]
