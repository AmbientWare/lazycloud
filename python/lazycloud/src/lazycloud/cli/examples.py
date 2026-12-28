from __future__ import annotations

from pathlib import Path
from typing import Annotated

import typer

from lazycloud._terminal.cards import result_card
from lazycloud._terminal.streams import console
from lazycloud.cli.components.options import language_option
from lazycloud.cli.components.output import emit, json_output_enabled, print_payload, table
from lazycloud.example_catalog import example_catalog, examples_url, write_projects
from lazycloud.programs.languages import DEFAULT_LANGUAGE

example_app = typer.Typer(help="List and download standalone example projects.")


@example_app.command("download", help="Write a bundled example project to disk.")
def example_download(
    ctx: typer.Context,
    name: Annotated[str, typer.Argument(metavar="NAME", help="An example's name, or all.")],
    language: Annotated[str, language_option(help="Language to write it in.")] = DEFAULT_LANGUAGE,
    output: Annotated[
        Path | None, typer.Option("--output", "-o", help="Folder to write to.")
    ] = None,
    force: Annotated[bool, typer.Option("--force", help="Overwrite example files.")] = False,
) -> None:
    catalog = example_catalog()
    url = examples_url()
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
        url = f"{catalog[name].url}/{language}"
    try:
        written = write_projects(selected, force=force)
    except ValueError as exc:
        raise typer.BadParameter(str(exc)) from exc
    emit(
        ctx,
        payload={
            "name": name,
            "language": language,
            "path": str(target),
            "files": written,
            "url": url,
        },
        view=result_card(
            {
                "path": str(target),
                "files": len(written),
                "source": url,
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
    language: Annotated[str | None, language_option(help="Only those in this language.")] = None,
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
                    "name": example.name,
                    "description": example.description,
                    "languages": list(example.projects),
                    "url": example.url,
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
                    example.name,
                    ", ".join(example.projects),
                    example.description,
                ]
                for example in examples
            ],
        )
    )
    console.print(f"Source: {examples_url()}")


__all__ = ["example_app"]
