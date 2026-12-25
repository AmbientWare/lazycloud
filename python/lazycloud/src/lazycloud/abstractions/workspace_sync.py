from __future__ import annotations

import threading
from collections.abc import Callable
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
                self.root,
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


def sync_changes(
    observer: BaseObserver,
    root: Path,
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
            current = snapshot_files(root)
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
    files: dict[str, FileState] = {}
    for path in collect_source_files(root):
        try:
            stat = path.stat()
        except FileNotFoundError:
            continue
        if not path.is_file():
            continue
        files[path.relative_to(root).as_posix()] = FileState(
            size=stat.st_size, mtime_ns=stat.st_mtime_ns, mode=stat.st_mode & 0o777
        )
    return files


__all__ = [
    "ContainerWorkspaceSyncer",
    "FileState",
    "WorkspaceSyncError",
    "snapshot_files",
    "sync_changes",
    "watch_files",
]
