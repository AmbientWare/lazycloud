from __future__ import annotations

import os
from abc import ABC, abstractmethod
from collections.abc import Callable, Iterator
from contextlib import contextmanager
from contextvars import ContextVar
from dataclasses import dataclass, field, replace
from typing import TYPE_CHECKING, Generic, ParamSpec, TypeVar

from pydantic import BaseModel, ValidationError

from lazycloud._shared.errors import rejected_values
from lazycloud.exceptions import ApiError, ConfigurationError

if TYPE_CHECKING:
    from lazycloud.clients.api import ApiClient
    from lazycloud.clients.databases import DatabasesClient
    from lazycloud.clients.storage import StorageClient
    from lazycloud.clients.workloads import WorkloadsClient

CONTAINER_API_ENV = "LAZYCLOUD_CONTAINER_API"

_CONTROL_WORKSPACE: ContextVar[str | None] = ContextVar(
    "lazycloud_control_workspace",
    default=None,
)
DEPLOY_TIMEOUT_SECONDS = 60.0
ClientT = TypeVar("ClientT")
P = ParamSpec("P")
RequestT = TypeVar("RequestT", bound=BaseModel)


class ApiConnection:
    """One API client, kept while the endpoint and the credentials stay what they are.

    Each `session` works out the workspace anew, so a call goes to the one chosen now.
    """

    def __init__(self, *, timeout_seconds: float = 10.0) -> None:
        self._timeout_seconds = timeout_seconds
        self._opened: tuple[ControlClientConfig, ApiClient] | None = None

    def session(self, workspace: str | None) -> tuple[ApiClient, str]:
        config = resolve_control_client_config(
            workspace=workspace, timeout_seconds=self._timeout_seconds
        )
        target = replace(config, workspace="")
        opened = self._opened
        if opened is None or opened[0] != target:
            opened = self._opened = (target, api_client(config))
        return opened[1], require_workspace(config)


class _InWorkspace:
    __slots__ = ()

    workspace: str | None


@dataclass(slots=True)
class WorkspaceObject(_InWorkspace, ABC, Generic[ClientT]):
    _connected: ClientT | None = field(default=None, kw_only=True, repr=False, compare=False)
    _connection: ApiConnection = field(
        default_factory=ApiConnection, init=False, repr=False, compare=False
    )

    @property
    def _client(self) -> ClientT:
        if self._connected is not None:
            return self._connected
        return self._connect(*self._connection.session(self.workspace))

    @abstractmethod
    def _connect(self, client: ApiClient, workspace: str) -> ClientT: ...


@dataclass(slots=True)
class StorageObject(WorkspaceObject["StorageClient"]):
    def _connect(self, client: ApiClient, workspace: str) -> StorageClient:
        from lazycloud.clients.storage import StorageClient

        return StorageClient(client, workspace)


@dataclass(frozen=True, slots=True)
class ControlClientConfig:
    endpoint: str
    token: str | None
    workspace: str
    timeout_seconds: float
    container_api: str | None = None


def resolve_control_client_config(
    *,
    workspace: str | None = None,
    timeout_seconds: float = 10.0,
) -> ControlClientConfig:
    from lazycloud.config import get_profile

    profile = get_profile()
    selected_workspace = workspace if workspace is not None else _CONTROL_WORKSPACE.get()
    token = profile.token.get_secret_value() or None
    return ControlClientConfig(
        endpoint=endpoint_url(profile.resolved_endpoint(), tls=profile.tls),
        token=token,
        workspace=(selected_workspace if selected_workspace is not None else profile.workspace),
        timeout_seconds=timeout_seconds,
        container_api=None if token else os.environ.get(CONTAINER_API_ENV, "").strip() or None,
    )


def endpoint_url(endpoint: str, *, tls: bool) -> str:
    selected = endpoint.strip()
    if not selected:
        raise ConfigurationError("the control plane endpoint cannot be empty")
    if "://" in selected:
        return selected.rstrip("/")
    scheme = "https" if tls else "http"
    return f"{scheme}://{selected}".rstrip("/")


def api_session(workspace: str | None, *, timeout_seconds: float = 10.0) -> tuple[ApiClient, str]:
    return ApiConnection(timeout_seconds=timeout_seconds).session(workspace)


def api_client(config: ControlClientConfig) -> ApiClient:
    from lazycloud.clients.api import ApiClient

    if config.container_api:
        return ApiClient(
            endpoint=config.endpoint,
            container_api=config.container_api,
            timeout_seconds=config.timeout_seconds,
        )
    if not config.token:
        raise ConfigurationError(
            "no access token is configured; run `lazycloud login` or set LAZYCLOUD_TOKEN"
        )
    return ApiClient(
        endpoint=config.endpoint, token=config.token, timeout_seconds=config.timeout_seconds
    )


def storage_client(workspace: str | None) -> StorageClient:
    from lazycloud.clients.storage import StorageClient

    return StorageClient(*api_session(workspace))


def databases_client(workspace: str | None) -> DatabasesClient:
    from lazycloud.clients.databases import DatabasesClient

    return DatabasesClient(*api_session(workspace))


def workloads_client(workspace: str | None, *, timeout_seconds: float = 10.0) -> WorkloadsClient:
    from lazycloud.clients.workloads import WorkloadsClient

    return WorkloadsClient(*api_session(workspace, timeout_seconds=timeout_seconds))


def valid_request(build: Callable[P, RequestT], *args: P.args, **fields: P.kwargs) -> RequestT:
    try:
        return build(*args, **fields)
    except ValidationError as exc:
        from lazycloud.contracts.api import ErrorCode

        raise ApiError(
            status_code=400, code=ErrorCode.invalid_request, message=rejected_values(exc)
        ) from None


def require_workspace(config: ControlClientConfig) -> str:
    workspace = config.workspace.strip()
    if not workspace:
        raise ConfigurationError(
            "no workspace is selected; give `workspace`, set LAZYCLOUD_WORKSPACE "
            "or run `lazycloud login`"
        )
    return workspace


@contextmanager
def control_workspace_scope(workspace: str) -> Iterator[None]:
    selected_workspace = workspace.strip()
    if not selected_workspace:
        yield
        return
    token = _CONTROL_WORKSPACE.set(selected_workspace)
    try:
        yield
    finally:
        _CONTROL_WORKSPACE.reset(token)


__all__ = [
    "DEPLOY_TIMEOUT_SECONDS",
    "ApiConnection",
    "ControlClientConfig",
    "StorageObject",
    "WorkspaceObject",
    "api_client",
    "api_session",
    "control_workspace_scope",
    "databases_client",
    "endpoint_url",
    "require_workspace",
    "resolve_control_client_config",
    "storage_client",
    "valid_request",
    "workloads_client",
]
