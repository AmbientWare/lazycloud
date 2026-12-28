from __future__ import annotations

import builtins
from dataclasses import dataclass, field
from pathlib import Path

from lazycloud.aio import AsyncTwin, threaded
from lazycloud.clients.workloads import WorkloadsClient, refuse_large_file
from lazycloud.contracts.api import FindInFilesRequest, ReplaceInFilesRequest
from lazycloud.control import valid_request
from lazycloud.exceptions import SdkError
from lazycloud.results import FileInfo, FileMatches, ReplacedFiles


@dataclass(frozen=True, slots=True)
class SandboxFiles:
    """A sandbox's files. A relative path is one under /workspace."""

    _container: str = field(repr=False)
    _client: WorkloadsClient = field(repr=False)

    def stat(self, path: str | Path) -> FileInfo:
        return self._client.stat_file(self._container, str(path))

    def list(self, path: str | Path) -> builtins.list[FileInfo]:
        """A directory's entries. One with more than 10,000 is an error."""
        listed = self._client.list_files(self._container, str(path))
        if listed.truncated:
            raise SdkError(f"{path} holds more entries than one listing returns")
        return listed.files

    def read(self, path: str | Path) -> bytes:
        """A whole file, of 64 MiB at most. A volume holds larger ones."""
        return self._client.download_file(self._container, str(path)).data

    def write(self, path: str | Path, data: bytes, *, mode: int = 0o644) -> None:
        """Write a whole file and the directories above it.

        The data is 64 MiB at most; a volume holds more.
        """
        self._client.upload_file(self._container, str(path), data, mode=mode)

    def upload(self, local_path: str | Path, path: str | Path) -> None:
        source = Path(local_path)
        refuse_large_file(str(path), source.stat().st_size)
        self.write(path, source.read_bytes())

    def download(self, path: str | Path, local_path: str | Path) -> None:
        data = self.read(path)
        target = Path(local_path)
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_bytes(data)

    def delete(self, path: str | Path) -> None:
        """Delete a file. A missing one is no error; a directory is."""
        self._client.delete_file(self._container, str(path))

    def create_dir(self, path: str | Path, *, mode: int = 0o755) -> None:
        self._client.create_directory(self._container, str(path), mode=mode)

    def delete_dir(self, path: str | Path) -> None:
        """Delete a directory and everything in it. A missing one is no error."""
        self._client.delete_directory(self._container, str(path))

    def find(self, path: str | Path, text: str) -> FileMatches:
        """Where the text files under a path hold a literal text."""
        request = valid_request(FindInFilesRequest, path=str(path), pattern=text)
        return self._client.find_in_files(self._container, request)

    def replace(self, path: str | Path, old: str, new: str) -> ReplacedFiles:
        """Put another text in place of a literal one in the text files under a path."""
        request = valid_request(ReplaceInFilesRequest, path=str(path), pattern=old, replacement=new)
        return self._client.replace_in_files(self._container, request)

    @property
    def aio(self) -> AsyncSandboxFiles:
        return AsyncSandboxFiles(self)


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
