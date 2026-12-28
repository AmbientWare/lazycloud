from __future__ import annotations

import builtins
from collections.abc import Callable
from dataclasses import dataclass, field
from pathlib import Path
from typing import TypeVar
from uuid import UUID

from pydantic import ValidationError

from lazycloud.aio import AsyncTwin, threaded
from lazycloud.clients.workloads import WorkloadsClient
from lazycloud.contracts.api import FindInFilesRequest, ReplaceInFilesRequest
from lazycloud.exceptions import SandboxFileError, SdkError
from lazycloud.results import FileInfo, FileMatches, ReplacedFiles

T = TypeVar("T")


@dataclass(frozen=True, slots=True)
class SandboxFiles:
    """A sandbox's files. A relative path is one under /workspace."""

    _container: UUID = field(repr=False)
    _client: WorkloadsClient = field(repr=False)

    def stat(self, path: str | Path) -> FileInfo:
        return self._call("stat", path, self._client.stat_file)

    def list(self, path: str | Path) -> builtins.list[FileInfo]:
        """A directory's entries. One with more than 10,000 is an error."""
        listed = self._call("list", path, self._client.list_files)
        if listed.truncated:
            raise self._failure(
                "list", path, "the directory holds more entries than one listing returns"
            )
        return listed.files

    def read(self, path: str | Path) -> bytes:
        return self._call("read", path, self._client.download_file).data

    def write(self, path: str | Path, data: bytes, *, mode: int = 0o644) -> None:
        """Write a whole file and the directories above it."""
        self._call(
            "write",
            path,
            lambda container, name: self._client.upload_file(container, name, data, mode=mode),
        )

    def upload(self, local_path: str | Path, path: str | Path) -> None:
        self.write(path, Path(local_path).read_bytes())

    def download(self, path: str | Path, local_path: str | Path) -> None:
        data = self.read(path)
        target = Path(local_path)
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_bytes(data)

    def delete(self, path: str | Path) -> None:
        """Delete a file. A missing one is no error; a directory is."""
        self._call("delete", path, self._client.delete_file)

    def create_dir(self, path: str | Path, *, mode: int = 0o755) -> None:
        self._call(
            "create directory",
            path,
            lambda container, name: self._client.create_directory(container, name, mode=mode),
        )

    def delete_dir(self, path: str | Path) -> None:
        """Delete a directory and everything in it. A missing one is no error."""
        self._call("delete directory", path, self._client.delete_directory)

    def find(self, path: str | Path, text: str) -> FileMatches:
        """Where the text files under a path hold a literal text."""
        return self._call(
            "find in",
            path,
            lambda container, name: self._client.find_in_files(
                container, FindInFilesRequest(path=name, pattern=text)
            ),
        )

    def replace(self, path: str | Path, old: str, new: str) -> ReplacedFiles:
        """Put another text in place of a literal one in the text files under a path."""
        return self._call(
            "replace in",
            path,
            lambda container, name: self._client.replace_in_files(
                container, ReplaceInFilesRequest(path=name, pattern=old, replacement=new)
            ),
        )

    @property
    def aio(self) -> AsyncSandboxFiles:
        return AsyncSandboxFiles(self)

    def _call(self, operation: str, path: str | Path, call: Callable[[UUID, str], T]) -> T:
        try:
            return call(self._container, str(path))
        except (SdkError, ValidationError) as exc:
            raise self._failure(operation, path, exc) from exc

    def _failure(self, operation: str, path: str | Path, reason: object) -> SandboxFileError:
        return SandboxFileError(
            f"{operation} {path}: {reason}",
            container_id=str(self._container),
            operation=operation,
            path=str(path),
        )


class AsyncSandboxFiles(AsyncTwin[SandboxFiles]):
    __slots__ = ()

    stat = threaded(SandboxFiles.stat)
    list = threaded(SandboxFiles.list)
    read = threaded(SandboxFiles.read)
    write = threaded(SandboxFiles.write)
    upload = threaded(SandboxFiles.upload)
    download = threaded(SandboxFiles.download)
    delete = threaded(SandboxFiles.delete)
    create_dir = threaded(SandboxFiles.create_dir)
    delete_dir = threaded(SandboxFiles.delete_dir)
    find = threaded(SandboxFiles.find)
    replace = threaded(SandboxFiles.replace)


__all__ = ["AsyncSandboxFiles", "SandboxFiles"]
