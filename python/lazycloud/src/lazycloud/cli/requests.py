from __future__ import annotations

from typing import Annotated

import typer

from lazycloud._terminal.formatting import timestamp
from lazycloud.cli.components.ids import parse_id
from lazycloud.cli.components.options import (
    LimitOption,
    RequiredAppOption,
    TimestampsOption,
    WholeLogTailOption,
    WorkspaceOption,
)
from lazycloud.cli.components.output import Rows, emit_rows, table
from lazycloud.cli.control import app_name
from lazycloud.cli.logs import print_entries
from lazycloud.clients.endpoints import http_request_logs, list_http_requests
from lazycloud.control import api_session

request_app = typer.Typer(help="See the requests endpoints and web apps served.")


@request_app.command("list", help="List an app's recent requests, newest first.")
def request_list(
    ctx: typer.Context,
    app: RequiredAppOption,
    workload: Annotated[
        str | None, typer.Option("--workload", help="Only this endpoint or web app, by name.")
    ] = None,
    limit: LimitOption = 50,
    workspace: WorkspaceOption = None,
) -> None:
    client, selected = api_session(workspace)
    name = app_name(client, selected, app)
    found = list_http_requests(client, selected, name, name=workload, limit=limit + 1)
    requests = Rows(found[:limit], more=len(found) > limit)
    rows: list[list[object]] = [
        [
            item.id,
            f"{item.name} {item.method} {item.path}",
            item.status,
            f"{item.duration_ms} ms",
            timestamp(item.started_at),
        ]
        for item in requests.items
    ]
    emit_rows(
        ctx, requests, table("Requests", ["id", "request", "status", "took", "started"], rows)
    )


@request_app.command("logs", help="Print what the workload wrote while serving a request.")
def request_logs(
    ctx: typer.Context,
    request_id: Annotated[
        str, typer.Argument(metavar="REQUEST_ID", help="The request's X-Request-Id.")
    ],
    tail: WholeLogTailOption = None,
    timestamps: TimestampsOption = False,
    workspace: WorkspaceOption = None,
) -> None:
    client, selected = api_session(workspace)
    entries = http_request_logs(client, selected, parse_id(request_id, "REQUEST_ID"))
    print_entries(ctx, entries if tail is None else entries[-tail:], timestamps=timestamps)


__all__ = ["request_app"]
