from __future__ import annotations

from pathlib import Path
from typing import Annotated

import typer

from lazycloud._terminal.cards import result_card
from lazycloud._terminal.streams import console
from lazycloud.cli.components.output import emit, json_output_enabled, print_payload, table
from lazycloud.example_catalog import SDK_REQUIREMENTS, example_catalog, write_projects

DEFAULT_LANGUAGE = "python"

example_app = typer.Typer(help="List and download standalone example projects.")


def _known_language(language: str | None) -> str | None:
    if language is not None and language not in SDK_REQUIREMENTS:
        raise typer.BadParameter(
            f"{language!r} is not a language examples come in: {', '.join(SDK_REQUIREMENTS)}"
        )
    return language


@example_app.command("download", help="Write a bundled example project to disk.")
def example_download(
    ctx: typer.Context,
    name: str,
    language: Annotated[
        str,
        typer.Option("--language", "-l", callback=_known_language, help="Language to write it in."),
    ] = DEFAULT_LANGUAGE,
    output: Annotated[Path | None, typer.Option("--output", "-o")] = None,
    force: Annotated[bool, typer.Option("--force", help="Overwrite example files.")] = False,
) -> None:
    catalog = example_catalog()
    target = output or Path("examples" if name == "all" else name)
    if name == "all":
        selected = {
            target / key: example.projects[language]
            for key, example in catalog.items()
            if language in example.projects
        }
    else:
        if name not in catalog:
            raise typer.BadParameter(f"unknown example: {name}; run 'lazycloud example list'")
        projects = catalog[name].projects
        if language not in projects:
            raise typer.BadParameter(
                f"{name} has no {language} project; it comes in {', '.join(projects)}"
            )
        selected = {target: projects[language]}
    try:
        written = write_projects(selected, force=force)
    except ValueError as exc:
        raise typer.BadParameter(str(exc)) from exc
    emit(
        ctx,
        payload={"name": name, "language": language, "path": str(target), "files": written},
        view=result_card(
            {
                "path": str(target),
                "files": len(written),
                "next": (
                    "Choose a project directory and follow its README.md."
                    if name == "all"
                    else "Open the project directory and follow README.md."
                ),
            },
            title="Example downloaded",
            tone="success",
        ),
    )


@example_app.command("list", help="List example projects bundled with this SDK.")
def example_list(
    ctx: typer.Context,
    language: Annotated[
        str | None,
        typer.Option(
            "--language", "-l", callback=_known_language, help="Only those in this language."
        ),
    ] = None,
) -> None:
    examples = [
        example
        for example in example_catalog().values()
        if language is None or language in example.projects
    ]
    if json_output_enabled(ctx):
        print_payload(
            ctx,
            [
                {
                    "name": example.manifest.name,
                    "description": example.manifest.description,
                    "languages": list(example.projects),
                    "size_bytes": example.projects[
                        language or next(iter(example.projects))
                    ].size_bytes,
                }
                for example in examples
            ],
        )
        return
    console.print(
        table(
            "Examples",
            ["name", "languages", "description"],
            [
                [
                    example.manifest.name,
                    ", ".join(example.projects),
                    example.manifest.description,
                ]
                for example in examples
            ],
        )
    )


__all__ = ["example_app"]
