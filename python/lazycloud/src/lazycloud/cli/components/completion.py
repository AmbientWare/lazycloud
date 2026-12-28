from __future__ import annotations

import os
import re
from collections.abc import Callable, Iterable, MutableMapping
from functools import wraps
from typing import Any

import typer
from typer.core import TyperGroup

from lazycloud.cli.control import selected_app
from lazycloud.clients.api import pages
from lazycloud.control import api_session
from lazycloud.programs import program_references
from lazycloud.terminal import Terminal

Completion = Callable[[typer.Context, str], list[str]]

_SPLIT_COLON = re.compile(r"\n:(?:\n|$)")


class CompletingGroup(TyperGroup):
    def _main_shell_completion(
        self, ctx_args: MutableMapping[str, Any], prog_name: str, complete_var: str | None = None
    ) -> None:
        variable = complete_var or f"_{prog_name}_COMPLETE".replace("-", "_").upper()
        if os.environ.get(variable, "").startswith("complete_"):
            _complete_references_in_bash()
            # The shell shows what this prints to stderr in the middle of the user's line.
            os.dup2(os.open(os.devnull, os.O_WRONLY), 2)
        super()._main_shell_completion(ctx_args, prog_name, complete_var)


def _offers(find: Callable[[typer.Context, str], Iterable[str]]) -> Completion:
    @wraps(find)
    def complete(ctx: typer.Context, incomplete: str) -> list[str]:
        try:
            return sorted(set(find(ctx, incomplete)))
        except Exception:
            return []

    return complete


@_offers
def complete_apps(ctx: typer.Context, incomplete: str) -> Iterable[str]:
    del incomplete
    client, workspace = api_session(ctx.params.get("workspace"))
    for page in pages(lambda cursor: client.list_apps(workspace, cursor=cursor)):
        yield from (app.name for app in page.apps)


@_offers
def complete_workloads(ctx: typer.Context, incomplete: str) -> Iterable[str]:
    del incomplete
    client, workspace = api_session(ctx.params.get("workspace"))
    app = selected_app(client, workspace, ctx.params.get("app"))
    for page in pages(
        lambda cursor: client.list_workloads(workspace, app=app, limit=1000, cursor=cursor)
    ):
        yield from (workload.name for workload in page.workloads)


@_offers
def complete_references(ctx: typer.Context, incomplete: str) -> Iterable[str]:
    """Before the colon the shell completes the file itself."""
    del ctx
    file, separator, _ = incomplete.partition(":")
    return program_references(file, terminal=Terminal(quiet=True)) if separator else ()


def _complete_references_in_bash() -> None:
    from typer._click.shell_completion import add_completion_class, split_arg_string
    from typer._completion_classes import BashComplete

    class ReferenceComplete(BashComplete):
        """Bash passes `app:hello` as three words, and replaces only the last with an answer."""

        def get_completion_args(self) -> tuple[list[str], str]:
            words = os.environ["COMP_WORDS"].split("\n")[: int(os.environ["COMP_CWORD"]) + 1]
            line = _SPLIT_COLON.sub(":", "\n".join(words))
            args = split_arg_string(line)[1:]
            return (args, "") if line.endswith("\n") else (args[:-1], args[-1])

        def complete(self) -> str:
            args, incomplete = self.get_completion_args()
            values = [item.value for item in self.get_completions(args, incomplete)]
            if ":" in os.environ["COMP_WORDS"].split("\n"):
                kept = incomplete.rfind(":") + 1
                values = [value[kept:] for value in values]
            return "\n".join(values)

    add_completion_class(ReferenceComplete, "bash")


__all__ = ["CompletingGroup", "complete_apps", "complete_references", "complete_workloads"]
