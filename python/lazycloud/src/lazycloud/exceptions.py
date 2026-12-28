from __future__ import annotations

from collections.abc import Sequence
from pathlib import Path
from typing import TYPE_CHECKING, Any

if TYPE_CHECKING:
    from lazycloud.contracts import api
    from lazycloud.session.task import Call


class SdkError(RuntimeError):
    """The class every error of the SDK derives from."""


class ConfigurationError(SdkError):
    """The SDK cannot tell where to send a call, or what it was given cannot name it."""


class ApiError(SdkError):
    """An answer that refused a request.

    It is the platform's, or, with no `code`, one of an object store or a proxy on the way.
    """

    def __init__(self, *, status_code: int, code: api.ErrorCode | None, message: str) -> None:
        self.status_code = status_code
        self.code = code
        self.message = message
        label = code.value if code is not None else f"HTTP {status_code}"
        super().__init__(f"{label}: {message}")


class ApiConnectionError(SdkError):
    """A request got no complete answer. The platform may have acted on it."""

    def __init__(self, method: str, url: str, reason: str) -> None:
        self.method = method
        self.url = url
        super().__init__(f"{method} {url}: {reason}")


class ProgramError(SdkError, ValueError):
    """The program, or a reference into it, cannot be loaded, built or deployed."""

    def __init__(self, message: str, *, hint: str = "") -> None:
        self.hint = hint
        super().__init__(message)


class DeploymentRefusedError(SdkError):
    """The platform refused a deploy before it changed anything."""

    def __init__(self, refusals: Sequence[api.DeploymentRefusal]) -> None:
        self.refusals = list(refusals)
        super().__init__(
            "\n".join(
                f"{refusal.kind.value} {refusal.name}: {refusal.message}; {refusal.remedy}"
                for refusal in self.refusals
            )
        )


class ImageBuildError(SdkError):
    """The platform refused an image, or its build failed."""

    def __init__(self, reason: str, *, image_id: str = "", build_id: str = "") -> None:
        self.image_id = image_id
        self.build_id = build_id
        self.reason = reason
        named = " ".join(
            ["image", *filter(None, [image_id]), *(["build", build_id] if build_id else [])]
        )
        super().__init__(f"{named} failed: {reason}")


class FunctionNotDeployedError(SdkError):
    def __init__(self, app: str, function: str, workspace: str) -> None:
        self.app = app
        self.function = function
        self.workspace = workspace
        super().__init__(
            f"function {app}.{function} is not deployed in workspace {workspace}; "
            "run `lazycloud deploy` first"
        )


class FunctionOperationError(SdkError):
    """A call could not be made, followed or read, for a reason other than its own failure."""


class RemoteTaskError(SdkError):
    """A task's failure. When its handler caused it, `type` names the handler's error."""

    def __init__(
        self,
        task_id: str,
        *,
        kind: api.FailureKind,
        type: str | None,
        message: str,
        traceback: str | None,
    ) -> None:
        self.task_id = task_id
        self.kind = kind
        self.type = type
        self.message = message
        self.traceback = traceback
        cause = type or (kind.value if kind.value != "user_error" else "")
        reason = f"{cause}: {message}" if cause else message
        super().__init__(f"task {task_id} failed: {reason}")
        if traceback:
            self.add_note(f"Remote traceback:\n{traceback.rstrip()}")


class MapSubmissionError(SdkError):
    """Only the first inputs were submitted. `submitted` holds their calls, which keep running."""

    def __init__(self, submitted: list[Call[Any]], requested: int, cause: Exception) -> None:
        self.submitted = submitted
        self.requested = requested
        super().__init__(
            f"submitted {len(submitted)} of {requested} inputs before failing: {cause}"
        )


class TaskCancelledError(SdkError):
    def __init__(self, task_id: str) -> None:
        self.task_id = task_id
        super().__init__(f"task {task_id} was cancelled")


class TaskNotFoundError(SdkError):
    def __init__(self, task_id: str) -> None:
        self.task_id = task_id
        super().__init__(f"task not found: {task_id}")


class WorkloadNotFoundError(SdkError):
    def __init__(self, reference: str, *, version: int | None = None) -> None:
        self.reference = reference
        super().__init__(
            f"workload not found: {reference}"
            if version is None
            else f"{reference} has no version {version}"
        )


class AmbiguousWorkloadError(SdkError):
    """Several apps have a workload of the name."""

    def __init__(self, name: str, apps: list[str]) -> None:
        self.name = name
        self.apps = apps
        super().__init__(
            f"workload {name} exists in apps {', '.join(apps)}; name its app or use its id"
        )


class WorkspaceNotFoundError(SdkError):
    def __init__(self, workspace: str) -> None:
        self.workspace = workspace
        super().__init__(f"workspace not found: {workspace}")


class DirectorySyncError(SdkError):
    """A local directory could not be kept in a container."""

    def __init__(self, reason: str, *, container_id: str, directory: str) -> None:
        self.container_id = container_id
        self.directory = directory
        super().__init__(f"sync {directory} to container {container_id}: {reason}")


class StorageTransferError(SdkError):
    """Bytes did not reach or leave the object store after the platform granted the transfer."""

    def __init__(self, action: str, reason: str) -> None:
        self.action = action
        super().__init__(f"storage {action} failed: {reason}")


class LocalFileChangedError(SdkError):
    """A local file shrank while it was uploading."""

    def __init__(self, path: Path, expected_bytes: int) -> None:
        self.path = path
        self.expected_bytes = expected_bytes
        super().__init__(f"{path} ended before byte {expected_bytes} while it was uploading")


class ArtifactNotFoundError(SdkError):
    def __init__(self, artifact_id: str) -> None:
        self.artifact_id = artifact_id
        super().__init__(f"artifact not found: {artifact_id}")


class DatabaseNotFoundError(SdkError):
    def __init__(self, name: str) -> None:
        self.name = name
        super().__init__(f"database not found: {name}")


class DatabaseUnavailableError(SdkError):
    """The workspace cannot have databases; `reason` is the platform's code for why."""

    def __init__(self, options: api.DatabaseOptions) -> None:
        self.reason = options.unavailable_reason
        super().__init__(options.unavailable_message or "this workspace cannot create databases")


class DatabaseNotListedError(SdkError):
    """A workload reads a database it does not list."""

    def __init__(self, secret: str, listing: str) -> None:
        self.secret = secret
        self.listing = listing
        super().__init__(f"{secret} is not set: list {listing} in this workload's databases=")


class DatabaseNotReadyError(SdkError):
    """The database failed, stopped, or was still starting when the wait ended."""

    def __init__(self, database: api.Database, problem: str) -> None:
        self.database = database
        status = database.status
        detail = status.message or (status.reason.value if status.reason else "")
        super().__init__(f"database {database.name} {problem}" + (f": {detail}" if detail else ""))


class SandboxConnectionError(SdkError):
    """A sandbox did not start or become ready, or its snapshot failed.

    One that `create` started was stopped, unless `cleanup_error` says why that failed.
    """

    def __init__(
        self, message: str, *, container_id: str, cleanup_error: Exception | None = None
    ) -> None:
        self.container_id = container_id
        self.cleanup_error = cleanup_error
        super().__init__(message)


class SandboxProcessError(SdkError):
    """A sandbox has no such process, or its command could not start."""

    def __init__(self, message: str, *, container_id: str, command: str) -> None:
        self.container_id = container_id
        self.command = command
        super().__init__(message)


class SandboxProcessTimeoutError(SandboxProcessError):
    """A command was still running when its timeout ended."""


class SandboxFileError(SdkError):
    """An operation on a sandbox's files failed."""

    def __init__(self, message: str, *, container_id: str, operation: str, path: str) -> None:
        self.container_id = container_id
        self.operation = operation
        self.path = path
        super().__init__(message)


__all__ = [
    "AmbiguousWorkloadError",
    "ApiConnectionError",
    "ApiError",
    "ArtifactNotFoundError",
    "ConfigurationError",
    "DatabaseNotFoundError",
    "DatabaseNotListedError",
    "DatabaseNotReadyError",
    "DatabaseUnavailableError",
    "DeploymentRefusedError",
    "DirectorySyncError",
    "FunctionNotDeployedError",
    "FunctionOperationError",
    "ImageBuildError",
    "LocalFileChangedError",
    "MapSubmissionError",
    "ProgramError",
    "RemoteTaskError",
    "SandboxConnectionError",
    "SandboxFileError",
    "SandboxProcessError",
    "SandboxProcessTimeoutError",
    "SdkError",
    "StorageTransferError",
    "TaskCancelledError",
    "TaskNotFoundError",
    "WorkloadNotFoundError",
    "WorkspaceNotFoundError",
]
