from __future__ import annotations

import builtins
import math
from collections.abc import Iterable, Iterator, Sequence
from dataclasses import dataclass, field
from pathlib import Path
from typing import TYPE_CHECKING, Literal, TypeAlias

from pydantic import JsonValue

from lazycloud._shared.paths import path_within
from lazycloud.control import StorageObject, storage_client, valid_request

if TYPE_CHECKING:
    from lazycloud.clients.storage import StorageClient
    from lazycloud.results import (
        CompletedPart,
        MultipartUpload,
        PresignedUrl,
        PresignMethod,
        VolumeFile,
        VolumeInfo,
    )

DEFAULT_VOLUME_MOUNT_ROOT = "/volumes"
MULTIPART_THRESHOLD_BYTES = 64 * 1024 * 1024
_UPLOAD_PART_SIZE_BYTES = 16 * 1024 * 1024
_MAX_UPLOAD_PARTS = 10_000

PresignMethodName: TypeAlias = Literal["get", "head", "put", "upload_part"]


@dataclass(frozen=True, slots=True)
class VolumeMount:
    name: str
    mount_path: str
    read_only: bool = False
    cloud_bucket: dict[str, JsonValue] | None = None


@dataclass(frozen=True, slots=True)
class CloudBucket:
    """An S3-compatible bucket a workload mounts.

    `access_key` and `secret_key` name the workspace secrets that hold its keys;
    hosts have no credentials of their own for it. `bucket` is `name` when unset.

    ```python
    from pathlib import Path

    from lazycloud import App, CloudBucket

    app = App("etl")
    bucket = CloudBucket(
        "my-data",
        "/data",
        access_key="MY_DATA_ACCESS_KEY",
        secret_key="MY_DATA_SECRET_KEY",
        region="us-east-1",
    )


    @app.function(volumes=[bucket])
    def read_input() -> str:
        return Path("/data/input.txt").read_text()
    ```
    """

    name: str
    mount_path: str
    access_key: str
    secret_key: str
    bucket: str | None = field(default=None, kw_only=True)
    prefix: str = field(default="", kw_only=True)
    region: str | None = field(default=None, kw_only=True)
    endpoint: str | None = field(default=None, kw_only=True)
    read_only: bool = field(default=False, kw_only=True)
    force_path_style: bool = field(default=False, kw_only=True)

    def __post_init__(self) -> None:
        _refuse_relative_mount(self.mount_path)
        if not self.access_key or not self.secret_key:
            raise ValueError("access_key and secret_key name the secrets that hold a bucket's keys")
        if ".." in self.prefix.split("/"):
            raise ValueError("a bucket's prefix cannot contain '..' path segments")

    def _mount(self) -> VolumeMount:
        from lazycloud.contracts.api import CloudBucketSpec

        prefix = self.prefix.strip().lstrip("/")
        if prefix and not prefix.endswith("/"):
            prefix += "/"
        spec = valid_request(
            CloudBucketSpec,
            bucket=self.bucket or self.name,
            prefix=prefix,
            region=self.region,
            endpoint=self.endpoint,
            force_path_style=self.force_path_style,
            access_key_secret=self.access_key,
            secret_key_secret=self.secret_key,
        )
        return VolumeMount(
            name=self.name,
            mount_path=self.mount_path,
            read_only=self.read_only,
            cloud_bucket=spec.model_dump(exclude_none=True),
        )


@dataclass(slots=True)
class Volume(StorageObject):
    """Files, named in the workspace, that any number of workloads mount.

    ```python
    from pathlib import Path

    from lazycloud import App, Volume

    app = App("models")
    models = Volume("models", "/models")


    @app.function(volumes=[models])
    def model_size() -> int:
        return Path("/models/weights.bin").stat().st_size


    if __name__ == "__main__":
        models.create()
        models.files.upload("weights.bin", "weights.bin")
    ```
    """

    name: str
    mount_path: str | None = None
    read_only: bool = field(default=False, kw_only=True)
    """Workloads that mount it can read its files and write none."""
    workspace: str | None = field(default=None, kw_only=True)

    def __post_init__(self) -> None:
        if self.mount_path is not None:
            _refuse_relative_mount(self.mount_path)

    @property
    def files(self) -> VolumeFiles:
        """The files in the volume, reached without mounting it."""
        return VolumeFiles(self)

    def create(self) -> VolumeInfo:
        """Create the volume, or return the one that already has this name."""
        return self._client.create_volume(self.name)

    def delete(self) -> None:
        """Delete the volume and all its files. The name is free again at once."""
        self._client.delete_volume(self.name)

    def path(self) -> Path:
        """Where a workload that mounts the volume finds it."""
        return Path(self.mount_path or f"{DEFAULT_VOLUME_MOUNT_ROOT}/{self.name}")

    def presigned_url(
        self,
        path: str | Path,
        *,
        method: PresignMethod | PresignMethodName = "get",
        expires: int = 3600,
        upload_id: str | None = None,
        part_number: int | None = None,
    ) -> PresignedUrl:
        """A URL anyone can use for one file for `expires` seconds.

        `upload_id` and `part_number` name the part an ``upload_part`` URL receives.
        """
        from lazycloud.contracts.api import PresignVolumeFileRequest

        fields: dict[str, object] = {
            "path": _path(path),
            "method": method,
            "expires_seconds": expires,
        }
        if upload_id is not None:
            fields["upload_id"] = upload_id
        if part_number is not None:
            fields["part_number"] = part_number
        request = valid_request(PresignVolumeFileRequest.model_validate, fields)
        return self._client.presign_volume_file(self.name, request)

    def create_multipart_upload(
        self, path: str | Path, size: int, *, part_size: int | None = None
    ) -> MultipartUpload:
        """Start an upload whose parts the caller sends to the URLs it returns.

        The platform chooses the size of the parts when `part_size` is unset.
        """
        from lazycloud.contracts.api import CreateVolumeUploadRequest

        fields: dict[str, object] = {"path": _path(path), "size_bytes": size}
        if part_size is not None:
            fields["part_size_bytes"] = part_size
        request = valid_request(CreateVolumeUploadRequest.model_validate, fields)
        return self._client.create_volume_upload(self.name, request)

    def complete_multipart_upload(
        self, path: str | Path, upload_id: str, parts: Sequence[CompletedPart]
    ) -> VolumeFile:
        """Make the uploaded parts the file."""
        from lazycloud.contracts.api import CompleteVolumeUploadRequest

        request = valid_request(
            CompleteVolumeUploadRequest, path=_path(path), upload_id=upload_id, parts=list(parts)
        )
        return self._client.complete_volume_upload(self.name, request)

    def abort_multipart_upload(self, path: str | Path, upload_id: str) -> None:
        """Drop an upload and the parts it has."""
        from lazycloud.contracts.api import AbortVolumeUploadRequest

        self._client.abort_volume_upload(
            self.name,
            valid_request(AbortVolumeUploadRequest, path=_path(path), upload_id=upload_id),
        )

    def _mount(self) -> VolumeMount:
        return VolumeMount(name=self.name, mount_path=str(self.path()), read_only=self.read_only)


@dataclass(frozen=True, slots=True)
class VolumeFiles:
    """A volume's files. Every path is relative to the top of the volume."""

    _volume: Volume = field(repr=False)

    @property
    def _client(self) -> StorageClient:
        return self._volume._client

    def stat(self, path: str | Path) -> VolumeFile:
        return self._client.stat_volume_file(self._volume.name, _path(path))

    def list(self, path: str | Path = "") -> Iterator[VolumeFile]:
        """The entries of one directory, the volume's top when unset; a missing one is empty."""
        from lazycloud.clients.api import pages

        directory = _path(path)
        for page in pages(
            lambda cursor: self._client.list_volume_files(
                self._volume.name, directory, cursor=cursor
            )
        ):
            yield from page.files

    def read(self, path: str | Path) -> bytes:
        from lazycloud.clients.storage import get_presigned

        return get_presigned(self._volume.presigned_url(path).url)

    def write(self, path: str | Path, data: bytes) -> None:
        """Write a whole file."""
        from lazycloud.clients.storage import put_presigned

        put_presigned(self._volume.presigned_url(path, method="put").url, data)

    def upload(self, local_path: str | Path, path: str | Path) -> None:
        """Upload a file to a path, or everything in a directory to under it.

        Files above 64 MiB go up as multipart uploads, a few parts at a time.
        """
        source = Path(local_path).expanduser().resolve()
        if not source.exists():
            raise FileNotFoundError(source)
        if source.is_file():
            self._upload_file(source, _path(path))
            return
        target = Path(_path(path))
        for file in sorted(item for item in source.rglob("*") if item.is_file()):
            self._upload_file(file, (target / file.relative_to(source)).as_posix())

    def download(self, path: str | Path, local_path: str | Path) -> None:
        """Download a file. One already there stays until the whole download has arrived."""
        from lazycloud.clients.storage import download_presigned

        target = Path(local_path).expanduser().resolve()
        target.parent.mkdir(parents=True, exist_ok=True)
        download_presigned(self._volume.presigned_url(path).url, target)

    def delete(self, path: str | Path) -> builtins.list[str]:
        """Delete a file, or a directory and everything in it, and return the files deleted.

        The platform refuses the top of the volume; `Volume.delete` deletes everything.
        """
        return self._client.delete_volume_files(self._volume.name, _path(path)).deleted

    def move(self, source: str | Path, destination: str | Path) -> VolumeFile:
        """Rename a file or directory."""
        return self._client.move_volume_file(self._volume.name, _path(source), _path(destination))

    def _upload_file(self, source: Path, path: str) -> None:
        from lazycloud.clients.storage import upload_file_parts

        size = source.stat().st_size
        if size <= MULTIPART_THRESHOLD_BYTES:
            self.write(path, source.read_bytes())
            return
        volume = self._volume
        upload = volume.create_multipart_upload(
            path, size, part_size=max(_UPLOAD_PART_SIZE_BYTES, math.ceil(size / _MAX_UPLOAD_PARTS))
        )
        try:
            parts = upload_file_parts(source, upload.parts)
            volume.complete_multipart_upload(path, upload.upload_id, parts)
        except BaseException:
            volume.abort_multipart_upload(path, upload.upload_id)
            raise


def volumes(*, workspace: str | None = None) -> Iterator[VolumeInfo]:
    """Every volume in the workspace, by name."""
    from lazycloud.clients.api import pages

    client = storage_client(workspace)
    for page in pages(lambda cursor: client.list_volumes(cursor=cursor)):
        yield from page.volumes


def volume_mounts(volumes: Iterable[Volume | CloudBucket]) -> list[VolumeMount]:
    mounts: list[VolumeMount] = []
    for volume in volumes:
        if not isinstance(volume, Volume | CloudBucket):
            raise TypeError(f"unsupported volume type: {type(volume).__name__}")
        mounts.append(volume._mount())
    return mounts


def _refuse_relative_mount(mount_path: str) -> None:
    if not mount_path.startswith("/"):
        raise ValueError(f"volume mount_path must be absolute, not {mount_path!r}")


def _path(path: str | Path) -> str:
    inside = path_within(str(path))
    if inside is None:
        raise ValueError(f'volume path "{path}" must be relative and stay inside the volume')
    return inside


__all__ = [
    "DEFAULT_VOLUME_MOUNT_ROOT",
    "MULTIPART_THRESHOLD_BYTES",
    "CloudBucket",
    "Volume",
    "VolumeFiles",
    "VolumeMount",
    "volume_mounts",
    "volumes",
]
