from __future__ import annotations

from typing import Annotated

import typer

from lazycloud._terminal.formatting import timestamp
from lazycloud.abstractions.image import Image, images
from lazycloud.cli.components.options import WorkspaceOption, YesOption
from lazycloud.cli.components.output import emit_deleted, emit_list, table
from lazycloud.cli.components.prompts import confirm_destructive

image_app = typer.Typer(help="Manage images.")


@image_app.command("list", help="List the images the workspace built or published.")
def image_list(
    ctx: typer.Context,
    workspace: WorkspaceOption = None,
) -> None:
    found = list(images(workspace=workspace))
    rows = [
        [
            item.id,
            item.kind.value,
            f"Python {item.python_version}" if item.python_version else "",
            item.architecture.value,
            "ready" if item.ready else "not ready",
            timestamp(item.created_at),
        ]
        for item in found
    ]
    emit_list(
        ctx,
        found,
        table("Images", ["id", "kind", "language", "architecture", "status", "created"], rows),
    )


@image_app.command("delete", help="Delete an image from the workspace.")
def image_delete(
    ctx: typer.Context,
    image_id: Annotated[str, typer.Argument(metavar="IMAGE_ID", help="ID of the image.")],
    yes: YesOption = False,
    workspace: WorkspaceOption = None,
) -> None:
    confirm_destructive(
        ctx,
        subject=f"image delete `{image_id}`",
        consequence="Deleting this image removes it from the workspace.",
        yes=yes,
    )
    Image(id=image_id, workspace=workspace).delete()
    emit_deleted(ctx, image_id, key="id")
