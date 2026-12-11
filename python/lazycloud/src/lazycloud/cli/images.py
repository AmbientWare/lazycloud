from __future__ import annotations

from typing import Annotated

import typer

from lazycloud._terminal.cards import notice_card
from lazycloud._terminal.formatting import timestamp
from lazycloud._terminal.streams import console
from lazycloud.abstractions.image import Image
from lazycloud.cli.components.output import emit, json_output_enabled, print_payload, table
from lazycloud.cli.components.prompts import confirm_destructive

image_app = typer.Typer(help="Manage images.")


@image_app.command("list", help="List the images the workspace built or published.")
def image_list(
    ctx: typer.Context,
    workspace: Annotated[str | None, typer.Option("--workspace")] = None,
) -> None:
    images = Image.list(workspace=workspace)
    if json_output_enabled(ctx):
        print_payload(ctx, [item.model_dump(mode="json") for item in images])
        return
    rows = [
        [
            item.id,
            item.kind.value,
            item.python_version,
            item.architecture.value,
            "ready" if item.ready else "not ready",
            timestamp(item.created_at),
        ]
        for item in images
    ]
    console.print(table("Images", ["id", "kind", "python", "type", "status", "created"], rows))


@image_app.command("delete", help="Delete an image from the workspace.")
def image_delete(
    ctx: typer.Context,
    image_id: str,
    yes: Annotated[bool, typer.Option("--yes", "-y", help="Skip confirmation.")] = False,
    workspace: Annotated[str | None, typer.Option("--workspace")] = None,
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
