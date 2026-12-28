from __future__ import annotations

from typing import Annotated

import typer

from lazycloud._shared.resources import binary_size
from lazycloud._terminal.cards import result_card
from lazycloud._terminal.formatting import dollars, timestamp
from lazycloud.cli.components.ids import parse_id
from lazycloud.cli.components.options import LimitOption, WorkspaceOption, YesOption
from lazycloud.cli.components.output import (
    emit,
    emit_deleted,
    emit_rows,
    first_rows,
    table,
)
from lazycloud.cli.components.prompts import confirm_destructive
from lazycloud.contracts.api import ErrorCode
from lazycloud.control import storage_client
from lazycloud.exceptions import ApiError

artifact_app = typer.Typer(help="Browse artifacts, inspect storage usage, and delete files.")


@artifact_app.command("list", help="List artifacts, newest first.")
def artifact_list(
    ctx: typer.Context,
    task_id: Annotated[
        str | None, typer.Option("--task-id", help="Only what this task saved.")
    ] = None,
    search: Annotated[
        str | None, typer.Option("--search", help="Only file names that contain this.")
    ] = None,
    limit: LimitOption = 100,
    workspace: WorkspaceOption = None,
) -> None:
    client = storage_client(workspace)
    task = parse_id(task_id, "--task-id") if task_id is not None else None
    artifacts = first_rows(
        lambda cursor, size: client.list_artifacts(
            task_id=task, search=search, limit=size, cursor=cursor
        ),
        lambda page: page.artifacts,
        limit,
        page_size=100,
    )
    rows: list[list[object]] = [
        [
            item.filename,
            item.state.value,
            binary_size(item.size_bytes),
            timestamp(item.created_at),
            item.id,
        ]
        for item in artifacts.items
    ]
    emit_rows(ctx, artifacts, table("Artifacts", ["name", "status", "size", "created", "id"], rows))


@artifact_app.command("usage", help="Show how much artifacts store.")
def artifact_usage(ctx: typer.Context, workspace: WorkspaceOption = None) -> None:
    usage = storage_client(workspace).get_artifact_summary()
    emit(
        ctx,
        payload=usage.model_dump(mode="json"),
        view=result_card(
            {
                "artifacts": usage.count,
                "size": binary_size(usage.size_bytes),
                "estimated a month": dollars(usage.estimated_monthly_nanos),
                "charged this month": dollars(usage.accrued_nanos),
                "kept for": f"{usage.retention_seconds / 86400:g} days",
            }
        ),
    )


@artifact_app.command("delete", help="Delete an artifact.")
def artifact_delete(
    ctx: typer.Context,
    artifact_id: Annotated[str, typer.Argument(metavar="ARTIFACT_ID", help="ID of the artifact.")],
    workspace: WorkspaceOption = None,
    yes: YesOption = False,
) -> None:
    selected = parse_id(artifact_id, "ARTIFACT_ID")
    confirm_destructive(
        ctx,
        subject=f"artifact delete `{artifact_id}`",
        consequence="This permanently removes the artifact and settles its storage charges.",
        yes=yes,
    )
    if not storage_client(workspace).delete_artifacts([selected]):
        raise ApiError(status_code=404, code=ErrorCode.not_found, message="artifact not found")
    emit_deleted(ctx, selected, key="id")


__all__ = ["artifact_app"]
