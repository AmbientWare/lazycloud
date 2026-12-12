from __future__ import annotations

from typing import Annotated

import typer

WorkspaceOption = Annotated[str | None, typer.Option("--workspace")]
YesOption = Annotated[bool, typer.Option("--yes", "-y", help="Skip confirmation.")]
DeploymentAppOption = Annotated[
    str | None,
    typer.Option("--app", help="App the deployment belongs to; needed when several apps share it."),
]

__all__ = ["DeploymentAppOption", "WorkspaceOption", "YesOption"]
