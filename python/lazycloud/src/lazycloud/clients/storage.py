from __future__ import annotations

import base64
from collections.abc import Callable, Iterator, Sequence
from concurrent.futures import ThreadPoolExecutor
from dataclasses import dataclass
from pathlib import Path
from tempfile import TemporaryDirectory
from typing import TypeVar

import httpx

from lazycloud.clients.api import (
    TRANSFER_ATTEMPTS,
    ApiClient,
    _api_error,
    _query,
    is_transient,
    retry,
    workspace_path,
)
from lazycloud.contracts.api import (
    AbortVolumeUploadRequest,
    Artifact,
    ArtifactPage,
    ArtifactSummary,
    ArtifactUpload,
    CompleteArtifactRequest,
    CompletedPart,
    CompleteVolumeUploadRequest,
    CreateArtifactRequest,
    CreateVolumeRequest,
    CreateVolumeUploadRequest,
    DeleteArtifactsRequest,
    DeletedArtifacts,
    DeletedVolumeFiles,
    DiskPage,
    MapEntry,
    MapEntryWrite,
    MapInfo,
    MapKeyPage,
    MoveVolumeFileRequest,
    MultipartUpload,
    PresignArtifactRequest,
    PresignedUrl,
    PresignVolumeFileRequest,
    PutQueueMessagesRequest,
    QueueInfo,
    QueueMessageResult,
    SetMapEntryRequest,
    UploadPart,
    Volume,
    VolumeFile,
    VolumeFilePage,
    VolumePage,
)
from lazycloud.control import valid_request
from lazycloud.exceptions import ApiError, LocalFileChangedError, StorageTransferError

_TRANSFER_TIMEOUT = httpx.Timeout(30.0, read=600.0, write=600.0)
_TRANSFER_CHUNK_BYTES = 1024 * 1024
_PART_CONCURRENCY = 4

T = TypeVar("T")


@dataclass
class StorageClient:
    api: ApiClient
    workspace: str

    def list_volumes(self, *, cursor: str | None = None) -> VolumePage:
        return self.api._send(
            VolumePage,
            "GET",
            workspace_path(self.workspace, "volumes"),
            params=_query(cursor=cursor),
        )

    def create_volume(self, name: str) -> Volume:
        return self.api._send(
            Volume,
            "POST",
            workspace_path(self.workspace, "volumes"),
            body=valid_request(CreateVolumeRequest, name=name),
        )

    def delete_volume(self, name: str) -> None:
        self.api._send(None, "DELETE", workspace_path(self.workspace, "volumes", name))

    def list_volume_files(
        self, volume: str, path: str, *, cursor: str | None = None
    ) -> VolumeFilePage:
        return self.api._send(
            VolumeFilePage,
            "GET",
            workspace_path(self.workspace, "volumes", volume, "files"),
            params=_query(path=path, cursor=cursor),
        )

    def delete_volume_files(self, volume: str, path: str) -> DeletedVolumeFiles:
        return self.api._send(
            DeletedVolumeFiles,
            "DELETE",
            workspace_path(self.workspace, "volumes", volume, "files"),
            params={"path": path},
        )

    def stat_volume_file(self, volume: str, path: str) -> VolumeFile:
        return self.api._send(
            VolumeFile,
            "GET",
            workspace_path(self.workspace, "volumes", volume, "files", "stat"),
            params={"path": path},
        )

    def move_volume_file(self, volume: str, source: str, destination: str) -> VolumeFile:
        return self.api._send(
            VolumeFile,
            "POST",
            workspace_path(self.workspace, "volumes", volume, "files", "move"),
            body=valid_request(
                MoveVolumeFileRequest.model_validate, {"from": source, "to": destination}
            ),
        )

    def presign_volume_file(self, volume: str, request: PresignVolumeFileRequest) -> PresignedUrl:
        return self.api._send(
            PresignedUrl,
            "POST",
            workspace_path(self.workspace, "volumes", volume, "files", "url"),
            body=request,
        )

    def create_volume_upload(
        self, volume: str, request: CreateVolumeUploadRequest
    ) -> MultipartUpload:
        return self.api._send(
            MultipartUpload,
            "POST",
            workspace_path(self.workspace, "volumes", volume, "uploads"),
            body=request,
        )

    def complete_volume_upload(
        self, volume: str, request: CompleteVolumeUploadRequest
    ) -> VolumeFile:
        return self.api._send(
            VolumeFile,
            "POST",
            workspace_path(self.workspace, "volumes", volume, "uploads", "complete"),
            body=request,
        )

    def abort_volume_upload(self, volume: str, request: AbortVolumeUploadRequest) -> None:
        self.api._send(
            None,
            "POST",
            workspace_path(self.workspace, "volumes", volume, "uploads", "abort"),
            body=request,
        )

    def list_disks(self, *, cursor: str | None = None) -> DiskPage:
        return self.api._send(
            DiskPage, "GET", workspace_path(self.workspace, "disks"), params=_query(cursor=cursor)
        )

    def delete_disk(self, name: str) -> None:
        self.api._send(None, "DELETE", workspace_path(self.workspace, "disks", name))

    def list_artifacts(
        self,
        *,
        task_id: str | None = None,
        search: str | None = None,
        limit: int,
        cursor: str | None = None,
    ) -> ArtifactPage:
        return self.api._send(
            ArtifactPage,
            "GET",
            workspace_path(self.workspace, "artifacts"),
            params=_query(
                task_id=task_id,
                search=search,
                limit=limit,
                cursor=cursor,
            ),
        )

    def create_artifact(self, request: CreateArtifactRequest) -> ArtifactUpload:
        return self.api._send(
            ArtifactUpload, "POST", workspace_path(self.workspace, "artifacts"), body=request
        )

    def get_artifact_summary(self) -> ArtifactSummary:
        return self.api._send(
            ArtifactSummary, "GET", workspace_path(self.workspace, "artifacts", "summary")
        )

    def get_artifact(self, artifact_id: str) -> Artifact:
        return self.api._send(
            Artifact, "GET", workspace_path(self.workspace, "artifacts", artifact_id)
        )

    def delete_artifacts(self, ids: Sequence[str]) -> list[str]:
        request = valid_request(DeleteArtifactsRequest, ids=list(ids))
        return self.api._send(
            DeletedArtifacts,
            "POST",
            workspace_path(self.workspace, "artifacts", "delete"),
            body=request,
        ).deleted

    def complete_artifact(self, artifact_id: str, request: CompleteArtifactRequest) -> Artifact:
        return self.api._send(
            Artifact,
            "POST",
            workspace_path(self.workspace, "artifacts", artifact_id, "complete"),
            body=request,
        )

    def presign_artifact(self, artifact_id: str, request: PresignArtifactRequest) -> PresignedUrl:
        return self.api._send(
            PresignedUrl,
            "POST",
            workspace_path(self.workspace, "artifacts", artifact_id, "url"),
            body=request,
        )

    def get_queue(self, name: str) -> QueueInfo:
        return self.api._send(QueueInfo, "GET", workspace_path(self.workspace, "queues", name))

    def delete_queue(self, name: str) -> None:
        self.api._send(None, "DELETE", workspace_path(self.workspace, "queues", name))

    def put_queue_messages(self, name: str, messages: Sequence[bytes]) -> None:
        request = valid_request(
            PutQueueMessagesRequest, messages=[base64.b64encode(item) for item in messages]
        )
        self.api._send(
            None, "POST", workspace_path(self.workspace, "queues", name, "messages"), body=request
        )

    def pop_queue_message(self, name: str) -> QueueMessageResult:
        return self.api._send(
            QueueMessageResult, "POST", workspace_path(self.workspace, "queues", name, "pop")
        )

    def peek_queue_message(self, name: str) -> QueueMessageResult:
        return self.api._send(
            QueueMessageResult, "GET", workspace_path(self.workspace, "queues", name, "head")
        )

    def get_map(self, name: str) -> MapInfo:
        return self.api._send(MapInfo, "GET", workspace_path(self.workspace, "maps", name))

    def delete_map(self, name: str) -> None:
        self.api._send(None, "DELETE", workspace_path(self.workspace, "maps", name))

    def list_map_keys(self, name: str, *, cursor: str | None = None) -> MapKeyPage:
        return self.api._send(
            MapKeyPage,
            "GET",
            workspace_path(self.workspace, "maps", name, "keys"),
            params=_query(cursor=cursor),
        )

    def get_map_entry(self, name: str, key: str) -> MapEntry:
        return self.api._send(
            MapEntry, "GET", workspace_path(self.workspace, "maps", name, "entries", key)
        )

    def set_map_entry(self, name: str, key: str, request: SetMapEntryRequest) -> MapEntryWrite:
        return self.api._send(
            MapEntryWrite,
            "PUT",
            workspace_path(self.workspace, "maps", name, "entries", key),
            body=request,
        )

    def delete_map_entry(self, name: str, key: str) -> None:
        self.api._send(None, "DELETE", workspace_path(self.workspace, "maps", name, "entries", key))


def put_presigned(url: str, content: bytes) -> str:
    with httpx.Client(timeout=_TRANSFER_TIMEOUT) as http:
        return _put(http, url, lambda: content, len(content))


def get_presigned(url: str) -> bytes:
    def fetch() -> bytes:
        response = httpx.get(url, timeout=_TRANSFER_TIMEOUT, follow_redirects=True)
        _check_transfer(response)
        return response.content

    return _transfer("download", fetch)


def download_presigned(url: str, destination: Path) -> None:
    def fetch() -> None:
        with httpx.stream("GET", url, timeout=_TRANSFER_TIMEOUT, follow_redirects=True) as response:
            if response.status_code >= 300:
                response.read()
                _check_transfer(response)
            with staged.open("wb") as target:
                for chunk in response.iter_bytes(_TRANSFER_CHUNK_BYTES):
                    target.write(chunk)

    with TemporaryDirectory(dir=destination.parent) as folder:
        staged = Path(folder) / destination.name
        _transfer("download", fetch)
        staged.replace(destination)


def upload_file_parts(source: Path, parts: Sequence[UploadPart]) -> list[CompletedPart]:
    with (
        httpx.Client(timeout=_TRANSFER_TIMEOUT) as http,
        ThreadPoolExecutor(max_workers=_PART_CONCURRENCY) as pool,
    ):

        def send(part: UploadPart) -> str:
            return _put(
                http,
                part.url,
                lambda: _file_range(source, part.offset, part.size_bytes),
                part.size_bytes,
            )

        etags = pool.map(send, parts)
        completed = [
            CompletedPart(number=part.number, etag=etag)
            for part, etag in zip(parts, etags, strict=True)
        ]
    return sorted(completed, key=lambda part: part.number)


def _put(
    http: httpx.Client, url: str, content: Callable[[], bytes | Iterator[bytes]], size: int
) -> str:
    def send() -> str:
        response = http.put(url, content=content(), headers={"Content-Length": str(size)})
        _check_transfer(response)
        return response.headers.get("ETag", "")

    return _transfer("upload", send)


def _transfer(action: str, attempt: Callable[[], T]) -> T:
    try:
        return retry(
            attempt,
            transient=lambda exc: isinstance(exc, httpx.TransportError) or is_transient(exc),
            attempts=TRANSFER_ATTEMPTS,
        )
    except ApiError as exc:
        if exc.code is not None:
            raise
        raise StorageTransferError(action, str(exc)) from exc
    except httpx.HTTPError as exc:
        raise StorageTransferError(action, str(exc) or type(exc).__name__) from exc


def _file_range(source: Path, offset: int, size: int) -> Iterator[bytes]:
    with source.open("rb") as file:
        file.seek(offset)
        remaining = size
        while remaining > 0:
            chunk = file.read(min(_TRANSFER_CHUNK_BYTES, remaining))
            if not chunk:
                raise LocalFileChangedError(source, offset + size)
            remaining -= len(chunk)
            yield chunk


def _check_transfer(response: httpx.Response) -> None:
    if response.status_code >= 300:
        raise _api_error(response)


__all__ = [
    "StorageClient",
    "download_presigned",
    "get_presigned",
    "put_presigned",
    "upload_file_parts",
]
