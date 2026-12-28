from __future__ import annotations

from typing import Annotated

import typer

from lazycloud.abstractions.image import Image
from lazycloud.abstractions.pod import Pod
from lazycloud.cli.components.options import WorkspaceOption
from lazycloud.cli.components.output import json_output_enabled
from lazycloud.cli.components.progress import command_terminal
from lazycloud.cli.execution import open_workload_shell
from lazycloud.control import control_workspace_scope
from lazycloud.programs import load_program


def dev(
    ctx: typer.Context,
    handler: Annotated[str | None, typer.Argument()] = None,
    sync_dir: Annotated[str, typer.Option("--sync", help="Directory to sync.")] = "./",
    workspace: WorkspaceOption = None,
) -> None:
    if json_output_enabled(ctx):
        raise typer.BadParameter("--json cannot be used with an interactive development session")
    terminal = command_terminal()
    with control_workspace_scope(workspace or ""):
        workload = (
            Pod(_app_slug="dev", name="dev", image=Image())
            if handler is None
            else load_program(handler, terminal=terminal).only("dev")
        )
        open_workload_shell(
            ctx, workload, sync_dir=sync_dir, workspace=workspace, terminal=terminal
        )


__all__ = ["dev"]
