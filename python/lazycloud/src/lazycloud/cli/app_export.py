from __future__ import annotations

from pathlib import Path
from typing import Annotated

import typer
from pydantic import JsonValue

from lazycloud._terminal.cards import result_card
from lazycloud.cli.components.options import WorkspaceOption, language_option
from lazycloud.cli.components.output import emit
from lazycloud.cli.control import app_name
from lazycloud.client_export import (
    ClientGenerationError,
    OpenApiSources,
    write_client_package,
)
from lazycloud.control import api_session
from lazycloud.programs.languages import DEFAULT_LANGUAGE, LANGUAGES

_DIRECTORIES = ", or ".join(
    [
        str(LANGUAGES[DEFAULT_LANGUAGE].clients),
        *(
            f"{item.clients} for {item.label}"
            for n, item in LANGUAGES.items()
            if n != DEFAULT_LANGUAGE
        ),
    ]
)


def app_export(
    ctx: typer.Context,
    app: Annotated[str, typer.Argument(metavar="APP", help="App name or ID.")],
    workspace: WorkspaceOption = None,
    language: Annotated[str, language_option(help="Language of the package.")] = DEFAULT_LANGUAGE,
    output: Annotated[
        Path | None,
        typer.Option(
            "--output",
            "-o",
            help="Directory of the packages.",
            show_default=_DIRECTORIES,
        ),
    ] = None,
    openapi: Annotated[
        list[str] | None,
        typer.Option(
            "--openapi",
            metavar="WEB=FILE",
            help="OpenAPI JSON file of a web app; repeat for several.",
        ),
    ] = None,
    openapi_path: Annotated[
        list[str] | None,
        typer.Option(
            "--openapi-path",
            metavar="WEB=/PATH",
            help="Path a web app serves its schema at; repeat for several.",
        ),
    ] = None,
) -> None:
    client, selected = api_session(workspace)
    files = _by_web_app(openapi, option="--openapi", value="path")
    paths = _by_web_app(openapi_path, option="--openapi-path", value="/path")
    try:
        payload = write_client_package(
            app=app_name(client, selected, app),
            workspace=selected,
            language=language,
            output=output,
            openapi=OpenApiSources({name: Path(path) for name, path in files.items()}, paths),
        )
    except (ClientGenerationError, ValueError, OSError) as exc:
        raise typer.BadParameter(str(exc)) from exc
    summary: dict[str, JsonValue] = {
        "package": payload["package"],
        "path": payload["path"],
        "resources": ", ".join(f"{item['kind']}:{item['name']}" for item in payload["resources"]),
        "web apps without schema": ", ".join(payload["web_without_schema"]) or "none",
    }
    emit(
        ctx,
        payload=payload,
        view=result_card(summary, title="Typed client written", tone="success"),
    )


def _by_web_app(entries: list[str] | None, *, option: str, value: str) -> dict[str, str]:
    given: dict[str, str] = {}
    for entry in entries or ():
        name, separator, text = entry.partition("=")
        if not separator or not name or not text or name in given:
            raise typer.BadParameter(f"{option} takes one WEB={value} per web app")
        given[name] = text
    return given


__all__ = ["app_export"]
