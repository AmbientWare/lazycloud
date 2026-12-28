from __future__ import annotations

from pathlib import Path
from typing import Annotated, Any

import typer

from lazycloud.cli.components.completion import complete_apps, complete_references
from lazycloud.cli.result_output import result_path
from lazycloud.programs.languages import LANGUAGES

_APP = "App name or ID."
_app = typer.Option("--app", metavar="APP", help=_APP, autocompletion=complete_apps)
_tail = typer.Option("--tail", "-n", min=1, max=1000, help="Show the last N lines.")
_REFERENCE = "A file and a name it registers, as app:hello; the file alone when it has one."

WorkspaceOption = Annotated[
    str | None,
    typer.Option("--workspace", help="Workspace to act in instead of the profile's."),
]
AppOption = Annotated[str | None, _app]
RequiredAppOption = Annotated[str, _app]
YesOption = Annotated[bool, typer.Option("--yes", "-y", help="Skip confirmation.")]
LimitOption = Annotated[int, typer.Option("--limit", min=1, help="Show at most this many rows.")]
SyncDirOption = Annotated[
    str | None,
    typer.Option("--sync-dir", help="Directory to keep in sync with the container."),
]

DEFAULT_TAIL = 250
TailOption = Annotated[int, _tail]
WholeLogTailOption = Annotated[int | None, _tail]
FollowOption = Annotated[bool, typer.Option("--follow", "-f", help="Follow new lines.")]
TimestampsOption = Annotated[bool, typer.Option("--timestamps", help="Print each line's time.")]

ResultOutputOption = Annotated[
    Path | None,
    typer.Option(
        "--output",
        "-o",
        help="Save the result to a .json or .txt file.",
        dir_okay=False,
        writable=True,
        callback=result_path,
    ),
]

_reference = typer.Argument(
    metavar="REFERENCE", help=_REFERENCE, autocompletion=complete_references
)
ReferenceArgument = Annotated[str, _reference]
OptionalReferenceArgument = Annotated[str | None, _reference]
AppArgument = Annotated[str, typer.Argument(metavar="APP", help=_APP, autocompletion=complete_apps)]


def wait_option(*, help: str) -> Any:
    return typer.Option("--wait", help=help)


def _known_language(name: str | None) -> str | None:
    if name is not None and name not in LANGUAGES:
        raise typer.BadParameter(f"{name!r} is not one of {', '.join(LANGUAGES)}")
    return name


def language_option(*, help: str) -> Any:
    return typer.Option(
        "--language", "-l", callback=_known_language, metavar=f"[{'|'.join(LANGUAGES)}]", help=help
    )


__all__ = [
    "DEFAULT_TAIL",
    "AppArgument",
    "AppOption",
    "FollowOption",
    "LimitOption",
    "OptionalReferenceArgument",
    "ReferenceArgument",
    "RequiredAppOption",
    "ResultOutputOption",
    "SyncDirOption",
    "TailOption",
    "TimestampsOption",
    "WholeLogTailOption",
    "WorkspaceOption",
    "YesOption",
    "language_option",
    "wait_option",
]
