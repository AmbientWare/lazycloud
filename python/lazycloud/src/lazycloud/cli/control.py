from __future__ import annotations

from lazycloud._shared.ids import canonical_id
from lazycloud.clients.api import ApiClient


def app_name(client: ApiClient, workspace: str, app: str) -> str:
    return client.get_app(workspace, app).name if canonical_id(app) else app


def selected_app(client: ApiClient, workspace: str, app: str | None) -> str | None:
    return None if app is None else app_name(client, workspace, app)


__all__ = ["app_name", "selected_app"]
