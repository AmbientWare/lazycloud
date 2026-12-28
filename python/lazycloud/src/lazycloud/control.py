from __future__ import annotations

import os
from abc import ABC, abstractmethod
from collections.abc import Iterator
from contextlib import contextmanager
from contextvars import ContextVar
from dataclasses import dataclass, field
from typing import TYPE_CHECKING, Generic, TypeVar

from lazycloud.exceptions import ConfigurationError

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
ClientT = TypeVar("ClientT")


class _InWorkspace:
    __slots__ = ()

    workspace: str | None


@dataclass(slots=True)
class WorkspaceObject(_InWorkspace, ABC, Generic[ClientT]):
    """Something in the workspace chosen when it is made, and the client that reaches it."""

    _connected: ClientT | None = field(default=None, kw_only=True, repr=False, compare=False)

    @property
    def _client(self) -> ClientT:
        if self._connected is None:
            self._connected = self._connect(resolve_control_client_config(workspace=self.workspace))
        return self._connected

    @abstractmethod
    def _connect(self, config: ControlClientConfig) -> ClientT: ...


@dataclass(slots=True)
class StorageObject(WorkspaceObject["StorageClient"]):
    def _connect(self, config: ControlClientConfig) -> StorageClient:
        return storage_client(config)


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
    """A client of the platform, and the workspace a call that names `workspace` acts in."""
    config = resolve_control_client_config(workspace=workspace, timeout_seconds=timeout_seconds)
    return api_client(config), require_workspace(config)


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
            "no access token is configured; run `lazycloud login --token <token>`"
        )
    return ApiClient(
        endpoint=config.endpoint, token=config.token, timeout_seconds=config.timeout_seconds
    )


def storage_client(config: ControlClientConfig) -> StorageClient:
    from lazycloud.clients.storage import StorageClient

    return StorageClient(api_client(config), require_workspace(config))


def databases_client(config: ControlClientConfig) -> DatabasesClient:
    from lazycloud.clients.databases import DatabasesClient

    return DatabasesClient(api_client(config), require_workspace(config))


def workloads_client(config: ControlClientConfig) -> WorkloadsClient:
    from lazycloud.clients.workloads import WorkloadsClient

    return WorkloadsClient(api_client(config), require_workspace(config))


def require_workspace(config: ControlClientConfig) -> str:
    workspace = config.workspace.strip()
    if not workspace:
        raise ConfigurationError(
            "no workspace is selected; pass --workspace or run "
            "`lazycloud login --token <token> --workspace <name>`"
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
    "workloads_client",
]
