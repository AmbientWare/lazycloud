from __future__ import annotations

import typer

from lazycloud._terminal.cards import notice_card
from lazycloud._terminal.formatting import timestamp
from lazycloud.abstractions.disk import Disk
from lazycloud.cli.components.options import WorkspaceOption, YesOption
from lazycloud.cli.components.output import emit, table
from lazycloud.cli.components.prompts import confirm_destructive
from lazycloud.cli.control import workspace_storage
from lazycloud.contracts import api
from lazycloud.terminal import humanize_bytes

disk_app = typer.Typer(help="Manage durable disks.")


@disk_app.command("list", help="List workspace disks.")
def disk_list(
    ctx: typer.Context,
    workspace: WorkspaceOption = None,
) -> None:
    disks = Disk.list(workspace=workspace)
    rows = [
        [
            item.name,
            item.status.value,
            humanize_bytes(item.size_bytes),
            humanize_bytes(item.stored_bytes),
            str(item.generation),
            timestamp(item.updated_at),
            disk_failure(item.failure),
        ]
        for item in disks
    ]
    emit(
        ctx,
        payload=[item.model_dump(mode="json") for item in disks],
        view=table(
            "Disks",
            ["name", "status", "size", "stored", "generation", "updated", "last failure"],
            rows,
        ),
    )


_FAILURE_LABELS = {
    api.DiskOperation.publish: "Saving while running failed",
    api.DiskOperation.release: "Saving after stop failed",
}


def disk_failure(failure: api.DiskFailure | None) -> str:
    if failure is None:
        return ""
    label = _FAILURE_LABELS[failure.operation]
    return f"{label} at {timestamp(failure.failed_at)}: {failure.message}"


@disk_app.command("delete", help="Delete a disk and everything written to it.")
def disk_delete(
    ctx: typer.Context,
    name: str,
    yes: YesOption = False,
    workspace: WorkspaceOption = None,
) -> None:
    confirm_destructive(
        ctx,
        subject=f"disk delete `{name}`",
        consequence="Deleting this disk removes everything written to it.",
        yes=yes,
    )
    workspace_storage(workspace=workspace).delete_disk(name)
    emit(
        ctx,
        payload={"name": name, "deleted": True},
        view=notice_card(f"Deleted {name}.", tone="success"),
    )
