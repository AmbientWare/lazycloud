from __future__ import annotations

from typing import Annotated

import typer

from lazycloud.abstractions.serve import serve_workload
from lazycloud.cli.components.output import json_output_enabled
from lazycloud.cli.components.progress import command_terminal
from lazycloud.programs import PREVIEWED_KINDS, load_program


def serve(
    ctx: typer.Context,
    handler: Annotated[str, typer.Argument()],
    timeout: Annotated[int, typer.Option("--timeout")] = 0,
    sync_dir: Annotated[str | None, typer.Option("--sync-dir", "--sync")] = None,
) -> None:
    if json_output_enabled(ctx):
        raise typer.BadParameter("--json cannot be used with the live serve stream")
    terminal = command_terminal()
    workload = load_program(handler, terminal=terminal).only("serve", PREVIEWED_KINDS)
    serve_workload(workload, timeout=timeout, sync_dir=sync_dir, terminal=terminal)
