from __future__ import annotations

from functools import partial
from typing import Annotated

import typer

from lazycloud._terminal.cards import notice_card
from lazycloud.cli.components.completion import complete_workloads
from lazycloud.cli.components.options import (
    DEFAULT_TAIL,
    AppOption,
    FollowOption,
    LimitOption,
    TailOption,
    TimestampsOption,
    WorkspaceOption,
    YesOption,
)
from lazycloud.cli.components.output import (
    emit,
    emit_deleted,
    emit_list,
    emit_rows,
    first_rows,
    table,
)
from lazycloud.cli.components.prompts import confirm_destructive
from lazycloud.cli.control import selected_app
from lazycloud.cli.logs import print_logs
from lazycloud.clients.api import ApiClient
from lazycloud.contracts.api import AppState
from lazycloud.control import api_session
from lazycloud.session.deployment import Workloads

workload_app = typer.Typer(help="Manage deployed workloads.")

WorkloadArgument = Annotated[
    str,
    typer.Argument(
        metavar="WORKLOAD", help="Workload name or ID.", autocompletion=complete_workloads
    ),
]


def _workloads(app: str | None, workspace: str | None) -> tuple[ApiClient, str, Workloads]:
    client, selected = api_session(workspace)
    return client, selected, Workloads(selected_app(client, selected, app), workspace=selected)


@workload_app.command("list", help="List deployed workloads.")
def workload_list(
    ctx: typer.Context,
    app: AppOption = None,
    limit: LimitOption = 100,
    workspace: WorkspaceOption = None,
) -> None:
    client, selected = api_session(workspace)
    name = selected_app(client, selected, app)
    workloads = first_rows(
        lambda cursor, size: client.list_workloads(selected, app=name, limit=size, cursor=cursor),
        lambda page: page.workloads,
        limit,
    )
    rows: list[list[object]] = [
        [item.name, item.app, item.kind, item.version, item.state.value, item.url, item.id]
        for item in workloads.items
    ]
    columns = ["name", "app", "kind", "version", "status", "url", "id"]
    emit_rows(ctx, workloads, table("Workloads", columns, rows))


@workload_app.command("start", help="Start a stopped workload.")
def workload_start(
    ctx: typer.Context,
    workload: WorkloadArgument,
    app: AppOption = None,
    workspace: WorkspaceOption = None,
) -> None:
    _, _, workloads = _workloads(app, workspace)
    started = workloads.start(workload)
    paused = started.app_state is AppState.paused
    emit(
        ctx,
        payload=started.model_dump(mode="json"),
        view=notice_card(
            f"{started.name} will start when its app {started.app} resumes; the app is paused.",
            hint=f"Run `lazycloud app resume {started.app}`.",
            tone="warning",
        )
        if paused
        else notice_card(f"Started {started.name}.", tone="success"),
    )


@workload_app.command(
    "stop", help="Stop workloads: running work finishes, queued work is cancelled."
)
def workload_stop(
    ctx: typer.Context,
    references: Annotated[
        list[str],
        typer.Argument(
            metavar="WORKLOAD", help="Workload names or IDs.", autocompletion=complete_workloads
        ),
    ],
    app: AppOption = None,
    workspace: WorkspaceOption = None,
) -> None:
    _, _, workloads = _workloads(app, workspace)
    for reference in references:
        workloads.get(reference)
    stopped = [workloads.stop(reference) for reference in references]
    emit_list(
        ctx,
        stopped,
        notice_card(f"Stopped {', '.join(item.name for item in stopped)}.", tone="success"),
    )


@workload_app.command("scale", help="Set how many containers a workload runs.")
def workload_scale(
    ctx: typer.Context,
    workload: WorkloadArgument,
    containers: Annotated[
        int, typer.Option("--containers", min=0, help="How many to keep running.")
    ],
    app: AppOption = None,
    workspace: WorkspaceOption = None,
) -> None:
    _, _, workloads = _workloads(app, workspace)
    scaled = workloads.scale(workload, containers)
    emit(
        ctx,
        payload=scaled.model_dump(mode="json"),
        view=notice_card(f"Set {scaled.name} to {containers} containers.", tone="success"),
    )


@workload_app.command("delete", help="Delete a workload and every version of it.")
def workload_delete(
    ctx: typer.Context,
    workload: WorkloadArgument,
    app: AppOption = None,
    yes: YesOption = False,
    workspace: WorkspaceOption = None,
) -> None:
    confirm_destructive(
        ctx,
        subject=f"workload delete `{workload}`",
        consequence="Deleting this workload stops it and deletes every deployed version.",
        yes=yes,
    )
    _, _, workloads = _workloads(app, workspace)
    deleted = workloads.delete(workload)
    emit_deleted(ctx, deleted.id, key="id", notice=f"Deleted {deleted.name}.")


@workload_app.command("logs", help="Print what a workload's containers wrote.")
def workload_logs(
    ctx: typer.Context,
    workload: WorkloadArgument,
    app: AppOption = None,
    tail: TailOption = DEFAULT_TAIL,
    follow: FollowOption = False,
    timestamps: TimestampsOption = False,
    workspace: WorkspaceOption = None,
) -> None:
    client, selected, workloads = _workloads(app, workspace)
    stream = partial(client.stream_output, selected, workloads.get(workload))
    print_logs(ctx, stream, tail=tail, follow=follow, timestamps=timestamps)


__all__ = ["workload_app"]
