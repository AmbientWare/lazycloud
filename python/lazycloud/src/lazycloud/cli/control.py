from __future__ import annotations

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
    "workloads",
    "workspace_databases",
    "workspace_storage",
]
