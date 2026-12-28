from __future__ import annotations

import io
import shutil
import tempfile
import zipfile
from dataclasses import dataclass, field
from pathlib import Path
from typing import TYPE_CHECKING, BinaryIO, Protocol

from lazycloud._shared.app_identity import NAME
from lazycloud._shared.ids import canonical_id
from lazycloud._shared.task_context import current_task_id
from lazycloud.clients.storage import StorageClient, upload_file_parts
from lazycloud.contracts.api import (
    CompleteArtifactRequest,
    CreateArtifactRequest,
    ErrorCode,
    PresignArtifactRequest,
)
from lazycloud.control import StorageObject, storage_client, valid_request
from lazycloud.exceptions import (
    ApiError,
    ArtifactNotFoundError,
    ConfigurationError,
    TaskNotFoundError,
)

if TYPE_CHECKING:
    from lazycloud.results import ArtifactInfo, PresignedUrl


class PILImage(Protocol):
    def save(self, fp: str | Path, format: str | None = None, **params: object) -> None: ...


class Artifact:
    """A file or directory to keep with a task's results. A directory is saved as a zip file."""

    def __init__(
        self,
        path: str | Path,
        *,
        name: str | None = None,
        content_type: str | None = None,
        task_id: str | None = None,
        workspace: str | None = None,
    ) -> None:
        """`name` is the file name it is saved as, the path's own when unset, and
        `task_id` the task it belongs to, the current one when unset."""
        self.path = Path(path)
        if not self.path.exists():
            raise FileNotFoundError(self.path)
        self.name = name
        self.content_type = content_type
        self.task_id = task_id if task_id is not None else current_task_id()
        self.workspace = workspace

    @classmethod
    def from_bytes(
        cls,
        data: bytes,
        *,
        name: str,
        content_type: str | None = None,
        task_id: str | None = None,
        workspace: str | None = None,
    ) -> Artifact:
        return cls.from_file(
            io.BytesIO(data),
            name=name,
            content_type=content_type,
            task_id=task_id,
            workspace=workspace,
        )

    @classmethod
    def from_file(
        cls,
        file: BinaryIO,
        *,
        name: str,
        content_type: str | None = None,
        task_id: str | None = None,
        workspace: str | None = None,
    ) -> Artifact:
        """What is left to read of an open file, saved as `name`."""
        target = _temporary_folder() / Path(name).name
        with target.open("wb") as copy:
            shutil.copyfileobj(file, copy)
        return cls(
            target, name=name, content_type=content_type, task_id=task_id, workspace=workspace
        )

    @classmethod
    def from_pil_image(cls, image: PILImage, format: str | None = "png") -> Artifact:
        target = _temporary_folder() / "artifact"
        if format:
            format = format.lstrip(".")
            target = target.with_suffix(f".{format.lower()}")
        image.save(target, format=format)
        return cls(target)

    def save(self) -> SavedArtifact:
        """Upload the artifact and keep it with its task.

        Outside a task it uploads nothing: it packs a directory to a temporary file
        and leaves a file where it is.
        """
        if not self.path.exists():
            raise FileNotFoundError(self.path)
        if not self.task_id:
            return SavedArtifact("", workspace=self.workspace, _path=self._packed())
        task = canonical_id(self.task_id)
        if task is None:
            raise TaskNotFoundError(self.task_id)
        client = storage_client(self.workspace)
        packed = self._packed()
        try:
            artifact_id = self._upload(client, task, packed)
        finally:
            if packed != self.path:
                shutil.rmtree(packed.parent, ignore_errors=True)
        return SavedArtifact(artifact_id, workspace=self.workspace)

    def _upload(self, client: StorageClient, task: str, file: Path) -> str:
        request = valid_request(
            CreateArtifactRequest,
            task_id=task,
            filename=self.name or file.name,
            size_bytes=file.stat().st_size,
        )
        if self.content_type:
            request.content_type = self.content_type
        created = client.create_artifact(request)
        parts = upload_file_parts(file, created.upload.parts)
        client.complete_artifact(
            created.artifact.id,
            CompleteArtifactRequest(parts=parts)
            if created.upload.upload_id is not None
            else CompleteArtifactRequest(),
        )
        return created.artifact.id

    def _packed(self) -> Path:
        if self.path.is_file():
            return self.path
        archive = _temporary_folder() / f"{self.path.name}.zip"
        with zipfile.ZipFile(
            archive, mode="w", compression=zipfile.ZIP_DEFLATED, compresslevel=9
        ) as packed:
            for path in sorted(item for item in self.path.rglob("*") if item.is_file()):
                packed.write(path, path.relative_to(self.path))
        return archive


@dataclass(slots=True)
class SavedArtifact(StorageObject):
    """An artifact the platform keeps, by its id. One saved outside a task has none."""

    id: str
    workspace: str | None = field(default=None, kw_only=True)
    _path: Path | None = field(default=None, kw_only=True)

    @property
    def path(self) -> Path | None:
        """The file on this machine of an artifact saved outside a task."""
        return self._path

    def info(self) -> ArtifactInfo:
        artifact = self._known_id()
        try:
            return self._client.get_artifact(artifact)
        except ApiError as exc:
            raise self._refused(exc) from exc

    def exists(self) -> bool:
        """Whether the platform still keeps the artifact."""
        try:
            self.info()
        except ArtifactNotFoundError:
            return False
        return True

    def public_url(self, expires: int = 3600) -> PresignedUrl:
        """A URL anyone can download the artifact from for `expires` seconds.

        It ends with the artifact's own retention at the latest.
        """
        artifact = self._known_id()
        try:
            return self._client.presign_artifact(
                artifact, valid_request(PresignArtifactRequest, expires_seconds=expires)
            )
        except ApiError as exc:
            raise self._refused(exc) from exc

    def delete(self) -> None:
        if not self._client.delete_artifacts([self._known_id()]):
            raise ArtifactNotFoundError(self.id)

    def _known_id(self) -> str:
        if not self.id:
            raise ConfigurationError(
                "the artifact was saved outside a task, so the platform does not have it"
            )
        known = canonical_id(self.id)
        if known is None:
            raise ArtifactNotFoundError(self.id)
        return known

    def _refused(self, exc: ApiError) -> Exception:
        return ArtifactNotFoundError(self.id) if exc.code is ErrorCode.not_found else exc


def _temporary_folder() -> Path:
    return Path(tempfile.mkdtemp(prefix=f"{NAME}-artifact-"))


__all__ = ["Artifact", "PILImage", "SavedArtifact"]
