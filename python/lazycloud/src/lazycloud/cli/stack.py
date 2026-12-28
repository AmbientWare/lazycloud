from __future__ import annotations

from pathlib import Path
from typing import Annotated

import typer

from lazycloud._terminal.cards import result_card
from lazycloud.cli.components.output import emit
from lazycloud.project_setup import project_is_set_up, set_up_project

stack_app = typer.Typer(help="Install and update agent skills and project rules in a repository.")

_Path = Annotated[Path, typer.Argument(metavar="PATH", help="Project directory.")]
_Force = Annotated[
    bool,
    typer.Option("--force", help="Replace skills of the same name that stack did not install."),
]


@stack_app.command("init", help="Write the skills and the rules section into a project.")
def stack_init(ctx: typer.Context, path: _Path = Path("."), force: _Force = False) -> None:
    _install(ctx, path, force, installed=False)


@stack_app.command("update", help="Refresh the skills and the rules section from this client.")
def stack_update(ctx: typer.Context, path: _Path = Path("."), force: _Force = False) -> None:
    _install(ctx, path, force, installed=True)


def _install(ctx: typer.Context, path: Path, force: bool, *, installed: bool) -> None:
    try:
        if project_is_set_up(path) != installed:
            raise ValueError(
                f"{path} already has the stack; run 'lazycloud stack update'"
                if not installed
                else f"{path} has no stack; run 'lazycloud stack init'"
            )
        result = set_up_project(path, force=force)
    except ValueError as exc:
        raise typer.BadParameter(str(exc)) from exc
    emit(
        ctx,
        payload={"rules": str(result.rules), "skills": list(result.skills)},
        view=result_card(
            {"rules": str(result.rules), "skills": ", ".join(result.skills)},
            title="Stack updated" if installed else "Stack installed",
            tone="success",
        ),
    )


__all__ = ["stack_app"]
