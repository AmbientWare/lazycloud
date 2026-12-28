from __future__ import annotations

from lazycloud.cli.components.ids import is_id
from lazycloud.clients.api import ApiClient
from lazycloud.clients.databases import DatabasesClient
from lazycloud.clients.storage import StorageClient
from lazycloud.clients.workloads import WorkloadsClient
from lazycloud.control import (
    api_client,
    databases_client,
    require_workspace,
    resolve_control_client_config,
    storage_client,
    workloads_client,
)


def api_session(
    *,
    workspace: str | None = None,
    timeout_seconds: float = 10.0,
) -> tuple[ApiClient, str]:
    config = resolve_control_client_config(workspace=workspace, timeout_seconds=timeout_seconds)
    return api_client(config), require_workspace(config)


def app_name(client: ApiClient, workspace: str, app: str) -> str:
    """The name of an app given by name or ID; only an ID costs a request."""
    return client.get_app(workspace, app).name if is_id(app) else app


def selected_app(client: ApiClient, workspace: str, app: str | None) -> str | None:
    return None if app is None else app_name(client, workspace, app)


def workloads(*, workspace: str | None = None, timeout_seconds: float = 10.0) -> WorkloadsClient:
    return workloads_client(
        resolve_control_client_config(workspace=workspace, timeout_seconds=timeout_seconds)
    )


def workspace_databases(
    *,
    workspace: str | None = None,
    timeout_seconds: float = 10.0,
) -> DatabasesClient:
    return databases_client(
        resolve_control_client_config(workspace=workspace, timeout_seconds=timeout_seconds)
    )


def workspace_storage(
    *,
    workspace: str | None = None,
    timeout_seconds: float = 10.0,
) -> StorageClient:
    return storage_client(
        resolve_control_client_config(workspace=workspace, timeout_seconds=timeout_seconds)
    )


__all__ = [
    "api_session",
    "app_name",
    "selected_app",
    "workloads",
    "workspace_databases",
    "workspace_storage",
]
