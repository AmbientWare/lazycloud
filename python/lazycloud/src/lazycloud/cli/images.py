from __future__ import annotations

import typer

from lazycloud._terminal.cards import notice_card
from lazycloud._terminal.formatting import timestamp
from lazycloud.abstractions.image import Image
from lazycloud.cli.components.options import WorkspaceOption, YesOption
from lazycloud.cli.components.output import emit, table
from lazycloud.cli.components.prompts import confirm_destructive

image_app = typer.Typer(help="Manage images.")


@image_app.command("list", help="List the images the workspace built or published.")
def image_list(
    ctx: typer.Context,
    workspace: WorkspaceOption = None,
) -> None:
    images = Image.list(workspace=workspace)
    rows = [
        [
            item.id,
            item.kind.value,
            f"Python {item.python_version}" if item.python_version else "",
            item.architecture.value,
            "ready" if item.ready else "not ready",
            timestamp(item.created_at),
        ]
        for item in images
    ]
    emit(
        ctx,
        payload=[item.model_dump(mode="json") for item in images],
        view=table("Images", ["id", "kind", "language", "type", "status", "created"], rows),
    )


@image_app.command("delete", help="Delete an image from the workspace.")
def image_delete(
    ctx: typer.Context,
    image_id: str,
    yes: YesOption = False,
    workspace: WorkspaceOption = None,
) -> None:
    confirm_destructive(
        ctx,
        subject=f"image delete `{image_id}`",
        consequence="Deleting this image removes it from the workspace.",
        yes=yes,
    )
    Image.from_id(image_id).delete(workspace=workspace)
    emit(
        ctx,
        payload={"id": image_id, "deleted": True},
        view=notice_card(f"Deleted {image_id}.", tone="success"),
    )
