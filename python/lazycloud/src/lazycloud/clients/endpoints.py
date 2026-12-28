from __future__ import annotations

from collections.abc import Iterator
from itertools import islice
from uuid import UUID

from lazycloud.clients.api import ApiClient, _path, _query, pages, workspace_path
from lazycloud.contracts.api import (
    ContainerLogEntry,
    ContainerLogList,
    Domain,
    DomainList,
    DomainRequest,
    HttpRequest,
    HttpRequestList,
    Preview,
    PreviewChanges,
    PreviewRequest,
)

PREVIEW_WAIT_SECONDS = 60
_WAIT_MARGIN_SECONDS = 15.0
_SYNC_TIMEOUT_SECONDS = 300.0


def create_preview(client: ApiClient, workspace: str, app: str, request: PreviewRequest) -> Preview:
    return client._send(
        Preview, "POST", workspace_path(workspace, "apps", app, "previews"), body=request
    )


def get_preview(
    client: ApiClient, workspace: str, preview: UUID, *, wait_seconds: int = 0
) -> Preview:
    return client._send(
        Preview,
        "GET",
        workspace_path(workspace, "previews", str(preview)),
        params={"wait_seconds": wait_seconds} if wait_seconds else None,
        read_timeout=wait_seconds + _WAIT_MARGIN_SECONDS if wait_seconds else None,
    )


def stop_preview(client: ApiClient, workspace: str, preview: UUID) -> Preview:
    return client._send(Preview, "DELETE", workspace_path(workspace, "previews", str(preview)))


def sync_preview_files(
    client: ApiClient, workspace: str, preview: UUID, source: str, *, wait_seconds: int = 0
) -> Preview:
    return client._send(
        Preview,
        "POST",
        workspace_path(workspace, "previews", str(preview), "files"),
        params={"wait_seconds": wait_seconds} if wait_seconds else None,
        body=PreviewChanges(source=source),
        read_timeout=wait_seconds + _SYNC_TIMEOUT_SECONDS,
    )


def stream_preview_output(
    client: ApiClient, workspace: str, preview: UUID, *, after: int = 0, follow: bool = False
) -> Iterator[ContainerLogEntry]:
    path = workspace_path(workspace, "previews", str(preview), "output")
    return client._stream_lines(ContainerLogEntry, path, after=after, tail=None, follow=follow)


def list_http_requests(
    client: ApiClient,
    workspace: str,
    app: str,
    *,
    name: str | None = None,
    limit: int = 50,
) -> list[HttpRequest]:
    def page(cursor: str | None) -> HttpRequestList:
        return client._send(
            HttpRequestList,
            "GET",
            workspace_path(workspace, "apps", app, "requests"),
            params=_query(name=name, limit=min(200, limit), cursor=cursor),
        )

    return list(islice((item for found in pages(page) for item in found.requests), limit))


def http_request_logs(client: ApiClient, workspace: str, request: UUID) -> list[ContainerLogEntry]:
    entries: list[ContainerLogEntry] = []
    after = 0
    while True:
        page = client._send(
            ContainerLogList,
            "GET",
            workspace_path(workspace, "requests", str(request), "logs"),
            params={"after": after, "limit": 1000},
        )
        entries.extend(page.logs)
        if len(page.logs) < 1000:
            return entries
        after = page.logs[-1].id


def create_domain(client: ApiClient, hostname: str) -> Domain:
    return client._send(Domain, "POST", "/v1/domains", body=DomainRequest(hostname=hostname))


def list_domains(client: ApiClient) -> list[Domain]:
    def page(cursor: str | None) -> DomainList:
        return client._send(
            DomainList, "GET", "/v1/domains", params=_query(limit=100, cursor=cursor)
        )

    return [domain for found in pages(page) for domain in found.domains]


def get_domain(client: ApiClient, hostname: str) -> Domain:
    return client._send(Domain, "GET", _path("v1", "domains", hostname))


def delete_domain(client: ApiClient, hostname: str) -> None:
    client._send(None, "DELETE", _path("v1", "domains", hostname))


__all__ = [
    "PREVIEW_WAIT_SECONDS",
    "create_domain",
    "create_preview",
    "delete_domain",
    "get_domain",
    "get_preview",
    "http_request_logs",
    "list_domains",
    "list_http_requests",
    "stop_preview",
    "stream_preview_output",
    "sync_preview_files",
]
