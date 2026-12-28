from __future__ import annotations

from typing import Annotated

import typer
from pydantic import JsonValue

from lazycloud._terminal.cards import notice_card, result_card
from lazycloud._terminal.formatting import timestamp
from lazycloud.cli.app_export import app_export
from lazycloud.cli.components.options import WorkspaceOption, YesOption
from lazycloud.cli.components.output import emit, emit_deleted, emit_list, table
from lazycloud.cli.components.prompts import confirm_destructive
from lazycloud.cli.control import api_session
from lazycloud.clients.api import pages
from lazycloud.contracts.api import App, LiveAppState

app_app = typer.Typer(help="Manage deployed apps.")
app_app.command("export", help="Write a typed package that calls an app.")(app_export)

AppArgument = Annotated[str, typer.Argument(metavar="APP", help="App name or ID.")]


@app_app.command("list", help="List deployed apps.")
def app_list(
    ctx: typer.Context,
    state: Annotated[
        LiveAppState | None, typer.Option("--state", help="Only apps in this state.")
    ] = None,
    workspace: WorkspaceOption = None,
) -> None:
    client, selected_workspace = api_session(workspace=workspace)
    apps = [
        item
        for page in pages(
            lambda cursor: client.list_apps(selected_workspace, state=state, cursor=cursor)
        )
        for item in page.apps
    ]
    rows: list[list[object]] = [
        [item.name, item.state.value, item.workloads, timestamp(item.created_at)] for item in apps
    ]
    emit_list(ctx, apps, table("Apps", ["name", "status", "workloads", "created"], rows))


@app_app.command("show", help="Show one deployed app.")
def app_show(
    ctx: typer.Context,
    app: AppArgument,
    workspace: WorkspaceOption = None,
) -> None:
    client, selected_workspace = api_session(workspace=workspace)
    response = client.get_app(selected_workspace, app)
    emit(ctx, payload=response.model_dump(mode="json"), view=result_card(_app_summary(response)))


@app_app.command("pause", help="Pause an app: running work finishes, queued work is cancelled.")
def app_pause(
    ctx: typer.Context,
    app: AppArgument,
    workspace: WorkspaceOption = None,
) -> None:
    client, selected_workspace = api_session(workspace=workspace)
    response = client.update_app(selected_workspace, app, paused=True)
    emit(
        ctx,
        payload=response.model_dump(mode="json"),
        view=notice_card(f"Paused {response.name}.", tone="success"),
    )


@app_app.command(
    "resume", help="Resume a paused app; workloads stopped by themselves stay stopped."
)
def app_resume(
    ctx: typer.Context,
    app: AppArgument,
    workspace: WorkspaceOption = None,
) -> None:
    client, selected_workspace = api_session(workspace=workspace)
    response = client.update_app(selected_workspace, app, paused=False)
    emit(
        ctx,
        payload=response.model_dump(mode="json"),
        view=notice_card(f"Resumed {response.name}.", tone="success"),
    )


@app_app.command("delete", help="Delete an app and its workloads.")
def app_delete(
    ctx: typer.Context,
    app: AppArgument,
    yes: YesOption = False,
    workspace: WorkspaceOption = None,
) -> None:
    confirm_destructive(
        ctx,
        subject=f"app delete `{app}`",
        consequence="Deleting this app stops its workloads and deletes every deployed version.",
        yes=yes,
    )
    client, selected_workspace = api_session(workspace=workspace)
    response = client.delete_app(selected_workspace, app)
    emit_deleted(ctx, response.id, key="id", notice=f"Deleted {response.name}.")


def _app_summary(app: App) -> dict[str, JsonValue]:
    return {
        "name": app.name,
        "status": app.state.value,
        "workloads": app.workloads,
        "created": timestamp(app.created_at),
    }


__all__ = ["app_app"]
