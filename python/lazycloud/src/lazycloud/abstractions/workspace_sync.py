from __future__ import annotations

import stat
import threading
from abc import ABC, abstractmethod
from collections.abc import Callable, Iterable
from concurrent.futures import ThreadPoolExecutor
from dataclasses import dataclass
from pathlib import Path

from watchdog.events import FileSystemEvent, FileSystemEventHandler
from watchdog.observers import Observer

from lazycloud.clients.api import is_transient
from lazycloud.clients.workloads import WorkloadsClient, refuse_large_file
from lazycloud.exceptions import DirectorySyncError, SdkError
from lazycloud.session.task import retry_transient
from lazycloud.source_sync import (
    SOURCE_IGNORE_FILE_WRITTEN_NOTICE,
    collect_source_files,
    ensure_source_ignore_file,
)
from lazycloud.terminal import Terminal

SYNC_DEBOUNCE_SECONDS = 0.1
SYNC_CONCURRENCY = 8
SYNC_RETRY_SECONDS = 2.0


@dataclass(frozen=True, slots=True)
class FileState:
    size: int
    mtime_ns: int
    mode: int


class FilesChangedError(Exception):
    pass


class DirectorySync(ABC):
    """Hands each change to a directory's files on, from a thread of its own.

    A failure is heard once and stands until a later sync succeeds. The files it met
    are not tried again until they differ, unless the failure may pass by itself.
    """

    def __init__(
        self, root: Path, *, synced: dict[str, FileState], terminal: Terminal | None = None
    ) -> None:
        self.root = root
        self.terminal = terminal
        self._synced = synced
        self._tried: dict[str, FileState] | None = None
        self._unsynced: set[str] = set()
        self._failure: Exception | None = None
        self._heard: tuple[str, dict[str, FileState] | None] | None = None
        self._stopped = threading.Event()
        self._wake = threading.Event()
        self._events = _FileEvents(self._wake)
        self._observer = Observer()
        self._thread: threading.Thread | None = None

    def files(self) -> dict[str, FileState]:
        return snapshot_files(self.root)

    def rescan(self) -> dict[str, FileState]:
        return self.files()

    @abstractmethod
    def apply(self, changed: list[str], removed: list[str]) -> None:
        pass

    def error(self, reason: str) -> SdkError:
        return SdkError(f"sync {self.root}: {reason}")

    def failed(self, failure: Exception) -> None:
        if self.terminal is not None:
            self.terminal.error(f"your last change was not synced: {failure}")

    def start(self) -> None:
        self._stopped.clear()
        self._tried = self._failure = None
        self._observer = Observer()
        self._observer.start()
        self.watch(self.root, recursive=True)
        self._wake.set()
        self._thread = threading.Thread(target=self._run, name="directory-sync", daemon=True)
        self._thread.start()

    def watch(self, directory: Path, *, recursive: bool = False) -> None:
        try:
            self._observer.schedule(self._events, str(directory), recursive=recursive)
        except OSError as exc:
            raise self.error(f"cannot watch {directory} for changes: {exc}") from exc

    def stop(self, *, wait: bool = True) -> None:
        self._stopped.set()
        self._wake.set()
        if wait and self._thread is not None:
            self._thread.join()

    def raise_if_failed(self) -> None:
        if self._failure is not None:
            raise self.error(str(self._failure)) from self._failure

    def superseded(self) -> bool:
        return self._stopped.is_set() or (self._wake.is_set() and self.files() != self._tried)

    def _run(self) -> None:
        try:
            while self._wake.wait() and not self._stopped.wait(SYNC_DEBOUNCE_SECONDS):
                self._wake.clear()
                try:
                    self._sync()
                except FilesChangedError:
                    self._tried = None
                except Exception as exc:
                    self._fail(exc)
        finally:
            self._observer.stop()
            self._observer.join()

    def _sync(self) -> None:
        tried, self._tried = self._tried, None
        self._tried = current = self.files()
        if current == tried:
            return
        self._tried = current = self.rescan()
        names = self._synced.keys() | current.keys()
        self._unsynced |= {n for n in names if self._synced.get(n) != current.get(n)}
        changed = sorted(self._unsynced & current.keys())
        removed = sorted(self._unsynced - current.keys())
        if self._unsynced:
            self.apply(changed, removed)
            self.detail(f"Synced {len(changed)} changed, {len(removed)} removed")
        self._synced, self._unsynced, self._failure = current, set(), None

    def _fail(self, failure: Exception) -> None:
        if self._stopped.is_set():
            return
        self._failure = failure
        heard = (str(failure), self._tried)
        if heard != self._heard:
            self._heard = heard
            self.failed(failure)
        if is_transient(failure) and not self._stopped.wait(SYNC_RETRY_SECONDS):
            self._tried = None
            self._wake.set()

    def detail(self, message: str) -> None:
        if self.terminal is not None:
            self.terminal.detail(message)


class ContainerWorkspaceSyncer(DirectorySync):
    def __init__(
        self,
        *,
        container_id: str,
        local_dir: str,
        client: WorkloadsClient,
        terminal: Terminal | None = None,
    ) -> None:
        root = Path(local_dir).expanduser().resolve()
        super().__init__(root, synced={}, terminal=terminal)
        self._container = container_id
        self._client = client

    def error(self, reason: str) -> DirectorySyncError:
        return DirectorySyncError(
            reason, container_id=str(self._container), directory=str(self.root)
        )

    def sync_once(self) -> None:
        if ensure_source_ignore_file(self.root):
            self.detail(SOURCE_IGNORE_FILE_WRITTEN_NOTICE)
        self._synced = self.files()
        self.apply(sorted(self._synced), [])
        count = len(self._synced)
        self.detail(f"Synced {count} file{'s' if count != 1 else ''}")

    def apply(self, changed: list[str], removed: list[str]) -> None:
        with ThreadPoolExecutor(max_workers=SYNC_CONCURRENCY) as pool:
            # What was removed goes first: a directory may stand where a file was.
            list(pool.map(self._delete, removed))
            list(pool.map(self._write, changed))

    def _write(self, relative: str) -> None:
        path = self.root / relative
        if not path.resolve().is_relative_to(self.root):
            raise self.error(f"source file escapes the directory: {relative}")
        try:
            found = path.stat()
            refuse_large_file(relative, found.st_size)
            content = path.read_bytes()
        except FileNotFoundError:
            return
        self._send(
            lambda: self._client.upload_file(
                self._container, relative, content, mode=found.st_mode & 0o777
            )
        )

    def _delete(self, relative: str) -> None:
        self._send(lambda: self._client.delete_file(self._container, relative))

    def _send(self, call: Callable[[], None]) -> None:
        retry_transient(call, not_found=lambda: self.error("the container is not running"))


class _FileEvents(FileSystemEventHandler):
    def __init__(self, wake: threading.Event) -> None:
        self._wake = wake

    def on_any_event(self, event: FileSystemEvent) -> None:
        if event.event_type in {"created", "modified", "deleted", "moved"}:
            self._wake.set()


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
    "DirectorySync",
    "FileState",
    "FilesChangedError",
    "snapshot_files",
    "snapshot_inputs",
]
