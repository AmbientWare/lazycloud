from __future__ import annotations

from typing import Any

from lazycloud._shared.http.errors import HttpApiError, http_api_error_from_body


class SdkError(RuntimeError):
    pass


class ConfigurationError(SdkError):
    pass


class ProgramError(SdkError, ValueError):
    """The program, or a reference into it, cannot be loaded, built or deployed."""

    def __init__(self, message: str, *, hint: str = "") -> None:
        self.hint = hint
        super().__init__(message)


class UnsupportedFeatureError(SdkError):
    def __init__(self, target: str, features: list[str]) -> None:
        self.target = target
        self.features = features
        super().__init__(
            f"{target} uses options the platform does not support yet: " + ", ".join(features)
        )


class FunctionNotDeployedError(SdkError):
    def __init__(self, app: str, function: str, workspace: str) -> None:
        self.app = app
        self.function = function
        self.workspace = workspace
        super().__init__(
            f"function {app}.{function} is not deployed in workspace {workspace}; "
            "run `lazycloud deploy` first"
        )


class RemoteTaskError(SdkError):
    def __init__(
        self,
        task_id: str,
        *,
        kind: str,
        type: str | None,
        message: str,
        traceback: str | None,
    ) -> None:
        self.task_id = task_id
        self.kind = kind
        self.type = type
        self.message = message
        self.traceback = traceback
        cause = type or (kind if kind != "user_error" else "")
        reason = f"{cause}: {message}" if cause else message
        super().__init__(f"task {task_id} failed: {reason}")
        if traceback:
            self.add_note(f"Remote traceback:\n{traceback.rstrip()}")


class FunctionOperationError(SdkError):
    pass


class MapSubmissionError(SdkError):
    def __init__(self, submitted: list[Any], requested: int, cause: Exception) -> None:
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


class DeploymentNotFoundError(SdkError):
    def __init__(self, reference: str, *, version: int | None = None) -> None:
        self.reference = reference
        super().__init__(
            f"deployment not found: {reference}"
            if version is None
            else f"{reference} has no version {version}"
        )


class AmbiguousDeploymentError(SdkError):
    def __init__(self, name: str, apps: list[str]) -> None:
        self.name = name
        self.apps = apps
        super().__init__(
            f"deployment {name} exists in apps {', '.join(apps)}; name its app or use its id"
        )


class WorkspaceNotFoundError(SdkError):
    def __init__(self, workspace: str) -> None:
        self.workspace = workspace
        super().__init__(f"workspace not found: {workspace}")


class SandboxConnectionError(RuntimeError):
    def __init__(
        self,
        message: str,
        *,
        container_id: str = "",
        state: str = "",
        cleanup_error: Exception | None = None,
    ) -> None:
        super().__init__(message)
        self.container_id = container_id
        self.state = state
        self.cleanup_error = cleanup_error


class SandboxProcessError(RuntimeError):
    pass


class SandboxProcessTimeoutError(SandboxProcessError):
    pass


class SandboxFileSystemError(RuntimeError):
    def __init__(
        self,
        message: str,
        *,
        operation: str = "",
        path: str = "",
        container_id: str = "",
    ) -> None:
        super().__init__(message)
        self.operation = operation
        self.path = path
        self.container_id = container_id


__all__ = [
    "AmbiguousDeploymentError",
    "ConfigurationError",
    "DeploymentNotFoundError",
    "FunctionNotDeployedError",
    "FunctionOperationError",
    "HttpApiError",
    "MapSubmissionError",
    "ProgramError",
    "RemoteTaskError",
    "SandboxConnectionError",
    "SandboxFileSystemError",
    "SandboxProcessError",
    "SandboxProcessTimeoutError",
    "SdkError",
    "TaskCancelledError",
    "TaskNotFoundError",
    "UnsupportedFeatureError",
    "WorkspaceNotFoundError",
    "http_api_error_from_body",
]
