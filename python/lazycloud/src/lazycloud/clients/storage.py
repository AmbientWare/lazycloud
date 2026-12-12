from __future__ import annotations

import base64
from collections.abc import Callable, Iterator, Sequence
from concurrent.futures import ThreadPoolExecutor
from dataclasses import dataclass
from datetime import datetime
from pathlib import Path
from tempfile import TemporaryDirectory
from typing import TypeVar
from uuid import UUID

import httpx

from lazycloud.clients.api import ApiClient, ApiError, _query, retry, workspace_path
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
    RemovedVolumeFiles,
    SetMapEntryRequest,
    UploadPart,
    Volume,
    VolumeFile,
    VolumeFilePage,
    VolumePage,
)
from lazycloud.exceptions import SdkError

_TRANSFER_TIMEOUT = httpx.Timeout(30.0, read=600.0, write=600.0)
_TRANSFER_CHUNK_BYTES = 1024 * 1024
_PART_CONCURRENCY = 4
_TRANSFER_ATTEMPTS = 5

T = TypeVar("T")


class StorageTransferError(SdkError):
    """Bytes did not reach or leave the object store; the control plane had answered."""

    def __init__(self, action: str, reason: str) -> None:
        self.action = action
        self.reason = reason
        super().__init__(f"storage {action} failed: {reason}")


class LocalFileChangedError(SdkError):
    """A local file shrank while it was uploading."""

    def __init__(self, path: Path, expected_bytes: int) -> None:
        self.path = path
        self.expected_bytes = expected_bytes
        super().__init__(f"{path} ended before byte {expected_bytes} while it was uploading")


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
            body=CreateVolumeRequest(name=name),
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

    def remove_volume_files(self, volume: str, path: str) -> RemovedVolumeFiles:
        return self.api._send(
            RemovedVolumeFiles,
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
            body=MoveVolumeFileRequest.model_validate({"from": source, "to": destination}),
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
        task_id: UUID | None = None,
        app: str | None = None,
        search: str | None = None,
        content_type: str | None = None,
        created_after: datetime | None = None,
        created_before: datetime | None = None,
        cursor: str | None = None,
    ) -> ArtifactPage:
        return self.api._send(
            ArtifactPage,
            "GET",
            workspace_path(self.workspace, "artifacts"),
            params=_query(
                task_id=str(task_id) if task_id is not None else None,
                app=app,
                search=search,
                content_type=content_type,
                created_after=created_after.isoformat() if created_after else None,
                created_before=created_before.isoformat() if created_before else None,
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

    def get_artifact(self, artifact_id: UUID) -> Artifact:
        return self.api._send(
            Artifact, "GET", workspace_path(self.workspace, "artifacts", str(artifact_id))
        )

    def delete_artifacts(self, ids: Sequence[UUID]) -> list[UUID]:
        request = DeleteArtifactsRequest(ids=list(ids))
        return self.api._send(
            DeletedArtifacts,
            "POST",
            workspace_path(self.workspace, "artifacts", "delete"),
            body=request,
        ).deleted

    def complete_artifact(self, artifact_id: UUID, request: CompleteArtifactRequest) -> Artifact:
        return self.api._send(
            Artifact,
            "POST",
            workspace_path(self.workspace, "artifacts", str(artifact_id), "complete"),
            body=request,
        )

    def presign_artifact(self, artifact_id: UUID, request: PresignArtifactRequest) -> PresignedUrl:
        return self.api._send(
            PresignedUrl,
            "POST",
            workspace_path(self.workspace, "artifacts", str(artifact_id), "url"),
            body=request,
        )

    def get_queue(self, name: str) -> QueueInfo:
        return self.api._send(QueueInfo, "GET", workspace_path(self.workspace, "queues", name))

    def delete_queue(self, name: str) -> None:
        self.api._send(None, "DELETE", workspace_path(self.workspace, "queues", name))

    def put_queue_messages(self, name: str, messages: Sequence[bytes]) -> None:
        request = PutQueueMessagesRequest(messages=[base64.b64encode(item) for item in messages])
        self.api._send(
            None, "POST", workspace_path(self.workspace, "queues", name, "messages"), body=request
        )

    def pop_queue_message(self, name: str, *, wait_seconds: int = 0) -> QueueMessageResult:
        return self.api._send(
            QueueMessageResult,
            "POST",
            workspace_path(self.workspace, "queues", name, "pop"),
            params={"wait_seconds": wait_seconds} if wait_seconds else None,
            read_timeout=wait_seconds + self.api.timeout_seconds if wait_seconds else None,
        )

    def peek_queue_message(self, name: str) -> QueueMessageResult:
        return self.api._send(
            QueueMessageResult, "GET", workspace_path(self.workspace, "queues", name, "head")
        )

    def get_map(self, name: str) -> MapInfo:
        return self.api._send(MapInfo, "GET", workspace_path(self.workspace, "maps", name))

    def delete_map(self, name: str) -> None:
        self.api._send(None, "DELETE", workspace_path(self.workspace, "maps", name))

    def list_map_keys(
        self, name: str, *, prefix: str | None = None, cursor: str | None = None
    ) -> MapKeyPage:
        return self.api._send(
            MapKeyPage,
            "GET",
            workspace_path(self.workspace, "maps", name, "keys"),
            params=_query(prefix=prefix, cursor=cursor),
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

    def delete_map_entry(self, name: str, key: str, *, if_revision: str | None = None) -> None:
        self.api._send(
            None,
            "DELETE",
            workspace_path(self.workspace, "maps", name, "entries", key),
            params=_query(if_revision=if_revision),
        )


def put_presigned(url: str, content: bytes) -> str:
    with httpx.Client(timeout=_TRANSFER_TIMEOUT) as http:
        return _put(http, url, lambda: content, len(content))


def get_presigned(url: str) -> bytes:
    def fetch() -> bytes:
        response = httpx.get(url, timeout=_TRANSFER_TIMEOUT, follow_redirects=True)
        _check_transfer(response, "download")
        return response.content

    return _transfer("download", fetch)


def download_presigned(url: str, destination: Path) -> None:
    def fetch() -> None:
        with httpx.stream("GET", url, timeout=_TRANSFER_TIMEOUT, follow_redirects=True) as response:
            if response.status_code >= 300:
                response.read()
                _check_transfer(response, "download")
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
        _check_transfer(response, "upload")
        return response.headers.get("ETag", "")

    return _transfer("upload", send)


def _transfer(action: str, attempt: Callable[[], T]) -> T:
    try:
        return retry(
            attempt,
            transient=lambda exc: isinstance(exc, httpx.TransportError),
            attempts=_TRANSFER_ATTEMPTS,
        )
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


def _check_transfer(response: httpx.Response, action: str) -> None:
    if response.status_code >= 300:
        raise ApiError(
            status_code=response.status_code,
            code=None,
            message=f"the object store refused the {action}: {response.text[:500]}",
        )


__all__ = [
    "LocalFileChangedError",
    "StorageClient",
    "StorageTransferError",
    "download_presigned",
    "get_presigned",
    "put_presigned",
    "upload_file_parts",
]
