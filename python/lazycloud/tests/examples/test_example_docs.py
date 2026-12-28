from __future__ import annotations

import re
import subprocess
import sys
from importlib.metadata import version
from pathlib import Path
from unittest.mock import MagicMock

import pytest
from lazycloud.cli.execution import DEFAULT_PROGRAM
from lazycloud.cli.main import build_public_cli
from lazycloud.example_catalog import Example, ExampleProject, example_catalog, write_projects
from lazycloud.exceptions import ProgramError
from lazycloud.programs import Selection, load_program
from lazycloud.terminal import Terminal
from typer.testing import CliRunner

REPOSITORY = Path(__file__).resolve().parents[4]
DOCS = REPOSITORY / "docs"
GUIDES = (DOCS / "getting-started" / "quickstart.mdx", *sorted((DOCS / "examples").glob("*.mdx")))
DOWNLOAD = re.compile(r"lazycloud example download ([a-z][a-z0-9-]*)")
FENCE = re.compile(r"^```([\w-]+) ([^\n]+)\n(.*?)^```", re.MULTILINE | re.DOTALL)
QUOTED_FILE = re.compile(r"^(?:#|//|--|<!--) ([\w./-]+\.\w+)(?: -->)?\n", re.MULTILINE)
CALLER = re.compile(r"lazycloud_?clients|\bIn (?:a file beside|the function)\b")
COMMAND_TARGET = re.compile(r"lazycloud (?:--json )?(?:deploy|run)(?: ([^\s`]+))?")


def quoted_files(text: str) -> list[tuple[str, str]]:
    quotes: list[tuple[str, str]] = []
    for kind, title, body in FENCE.findall(text):
        if kind == "bash":
            continue
        if "." in title:
            quotes.append((title, body))
            continue
        before, *named = QUOTED_FILE.split(body)
        if not before and named:
            quotes += [
                (path, code.rstrip("\n") + "\n")
                for path, code in zip(named[::2], named[1::2], strict=True)
            ]
        else:
            assert CALLER.search(body), f"a {title} block names no file:\n{body}"
    return quotes


@pytest.mark.parametrize("page", GUIDES, ids=lambda page: page.stem)
def test_quoted_code_matches_the_shipped_project(page: Path) -> None:
    text = page.read_text(encoding="utf-8")
    quotes = quoted_files(text)
    if not quotes:
        return
    names = set(DOWNLOAD.findall(text)) - {"all"}
    assert len(names) == 1, f"{page.name} downloads more than one example: {sorted(names)}"
    projects = example_catalog()[names.pop()].projects.values()
    for path, body in quotes:
        files = [project.content[path] for project in projects if path in project.content]
        assert files, f"{page.name} quotes {path}, which no project has"
        assert any(body in file.decode("utf-8") for file in files), (
            f"{page.name} quotes {path} with code that differs from the project"
        )


@pytest.mark.parametrize(
    ("options", "path", "requirement"),
    [
        pytest.param([], "pyproject.toml", '"lazycloud-client=={}"', id="python-by-default"),
        pytest.param(
            ["--language", "go"], "go.mod", "github.com/AmbientWare/lazycloud-go v{}\n", id="go"
        ),
    ],
)
def test_a_download_is_in_the_chosen_language_and_requires_the_sdk_that_supplied_it(
    options: list[str], path: str, requirement: str, tmp_path: Path
) -> None:
    download = ["example", "download", "quickstart", "--output", str(tmp_path), *options]
    downloaded = CliRunner().invoke(build_public_cli(), download)
    assert downloaded.exit_code == 0, downloaded.output
    written = (tmp_path / path).read_text(encoding="utf-8")
    assert requirement.format(version("lazycloud-client")) in written


@pytest.mark.usefixtures("isolated_imports")
@pytest.mark.parametrize("example", example_catalog().values(), ids=example_catalog())
def test_every_language_of_an_example_runs_the_same_commands_on_the_same_workloads(
    example: Example, tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    prepare = {"python": prepare_python, "go": prepare_go}
    defined: dict[str, dict[str, set[tuple[str, str, str]]]] = {}
    for language, project in example.projects.items():
        directory = tmp_path / language
        write_projects({directory: project})
        monkeypatch.chdir(directory)
        prepare[language](project, directory, monkeypatch)
        defined[language] = {
            target: {
                (app.app, workload.kind.value, workload.resource_name)
                for app in load(target, project, monkeypatch).definitions()
                for workload in app.functions
            }
            for target in readme_targets(project)
        }

    expected = next(iter(defined.values()))
    assert all(expected.values())
    for language, found in defined.items():
        assert found == expected, f"the {language} project differs"


def readme_targets(project: ExampleProject) -> list[str]:
    commands = COMMAND_TARGET.findall(project.content["README.md"].decode("utf-8"))
    assert commands, "the README names nothing to run or deploy"
    return sorted({target or DEFAULT_PROGRAM for target in commands})


def prepare_python(
    project: ExampleProject, directory: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    # `uv sync`, the first command of every README, writes the lockfile an image definition reads.
    (directory / "uv.lock").write_text("version = 1\n", encoding="utf-8")
    monkeypatch.setattr(sys, "path", [str(directory), *sys.path])
    for name in tuple(sys.modules):
        if name.partition(".")[0] in top_level_modules(project):
            monkeypatch.delitem(sys.modules, name)


def prepare_go(project: ExampleProject, directory: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    sdk = f"-replace=github.com/AmbientWare/lazycloud-go={REPOSITORY / 'go'}"
    subprocess.run(["go", "mod", "edit", sdk], cwd=directory, check=True)
    subprocess.run(["go", "mod", "tidy"], cwd=directory, check=True)


def load(target: str, project: ExampleProject, monkeypatch: pytest.MonkeyPatch) -> Selection:
    while True:
        try:
            return load_program(target, terminal=Terminal(quiet=True))
        except ProgramError as failed:
            missing = failed.__cause__
            if (
                not isinstance(missing, ModuleNotFoundError)
                or not missing.name
                or missing.name.partition(".")[0] in top_level_modules(project)
            ):
                raise
            monkeypatch.setitem(sys.modules, missing.name, MagicMock())


def top_level_modules(project: ExampleProject) -> set[str]:
    return {Path(path).parts[0].removesuffix(".py") for path in project.content}
