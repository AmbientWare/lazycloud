from __future__ import annotations

from typing import Annotated, Any

import typer

from lazycloud.programs.languages import LANGUAGES

WorkspaceOption = Annotated[str | None, typer.Option("--workspace")]
YesOption = Annotated[bool, typer.Option("--yes", "-y", help="Skip confirmation.")]
DeploymentAppOption = Annotated[
    str | None,
    typer.Option("--app", help="App the deployment belongs to; needed when several apps share it."),
]


def _known_language(name: str | None) -> str | None:
    if name is not None and name not in LANGUAGES:
        raise typer.BadParameter(f"{name!r} is not one of {', '.join(LANGUAGES)}")
    return name


def language_option(*, help: str) -> Any:
    return typer.Option(
        "--language", "-l", callback=_known_language, metavar=f"[{'|'.join(LANGUAGES)}]", help=help
    )


__all__ = ["DeploymentAppOption", "WorkspaceOption", "YesOption", "language_option"]
