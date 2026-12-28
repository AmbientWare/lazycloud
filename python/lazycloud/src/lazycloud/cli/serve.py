from __future__ import annotations

from typing import Annotated

import typer

from lazycloud.abstractions.serve import serve_workload
from lazycloud.cli.components.options import ReferenceArgument, SyncDirOption, WorkspaceOption
from lazycloud.cli.components.output import refuse_json
from lazycloud.cli.components.progress import command_terminal
from lazycloud.control import control_workspace_scope
from lazycloud.programs import PREVIEWED_KINDS, load_program


def serve(
    ctx: typer.Context,
    reference: ReferenceArgument,
    timeout: Annotated[
        int | None,
        typer.Option(
            "--timeout", min=1, help="Seconds before the preview stops; it runs on when left out."
        ),
    ] = None,
    sync_dir: SyncDirOption = None,
    workspace: WorkspaceOption = None,
) -> None:
    refuse_json(ctx, "the live output of a preview")
    terminal = command_terminal()
    with control_workspace_scope(workspace or ""):
        workload = load_program(reference, terminal=terminal).only("serve", PREVIEWED_KINDS)
        serve_workload(
            workload,
            timeout=timeout or 0,
            sync_dir=sync_dir,
            workspace=workspace or workload.workspace,
            terminal=terminal,
        )
