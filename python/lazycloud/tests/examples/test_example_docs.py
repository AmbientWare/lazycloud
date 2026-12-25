from __future__ import annotations

import importlib
import json
import os
import re
import subprocess
import sys
from importlib.metadata import version
from pathlib import Path
from unittest.mock import MagicMock

import pytest
from lazycloud.cli.main import build_public_cli
from lazycloud.example_catalog import ExampleProject, example_catalog, write_projects
from typer.testing import CliRunner

import lazycloud

REPOSITORY = Path(__file__).resolve().parents[4]
DOCS = REPOSITORY / "docs" / "examples"
DOWNLOAD = re.compile(r"lazycloud example download ([a-z][a-z0-9-]*)")
# A title with a dot is a file's path; the others are a tab's language.
FENCE = re.compile(r"^```[\w-]+ ([^\s`]*\.[^\s`]*)[^\n]*\n(.*?)^```", re.MULTILINE | re.DOTALL)
COMMAND_TARGET = re.compile(r"lazycloud (?:--json )?(?:deploy|run) ([^\s`]+)")


def shipped(language: str) -> dict[str, ExampleProject]:
    return {
        name: example.projects[language]
        for name, example in example_catalog().items()
        if language in example.projects
    }


def readme_targets(project: ExampleProject) -> list[str]:
    targets = sorted(set(COMMAND_TARGET.findall(project.content["README.md"].decode("utf-8"))))
    assert targets, "the README names nothing to run or deploy"
    return targets


@pytest.mark.parametrize("page", sorted(DOCS.glob("*.mdx")), ids=lambda page: page.stem)
def test_titled_code_blocks_match_the_shipped_project(page: Path) -> None:
    text = page.read_text(encoding="utf-8")
    quotes = FENCE.findall(text)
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
@pytest.mark.parametrize("project", shipped("python").values(), ids=shipped("python"))
def test_every_python_example_imports_and_exports_its_apps(
    project: ExampleProject, tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    write_projects({tmp_path: project})
    # `uv sync`, the first command of every README, writes the lockfile an image definition reads.
    (tmp_path / "uv.lock").write_text("version = 1\n", encoding="utf-8")
    monkeypatch.chdir(tmp_path)
    monkeypatch.setattr(sys, "path", [str(tmp_path), *sys.path])
    modules = {Path(path).parts[0].removesuffix(".py") for path in project.content}
    for name in tuple(sys.modules):
        if name.partition(".")[0] in modules:
            monkeypatch.delitem(sys.modules, name)

    apps: dict[str, lazycloud.App] = {}
    for target in readme_targets(project):
        module = None
        while module is None:
            try:
                module = importlib.import_module(target.partition(":")[0])
            except ModuleNotFoundError as missing:
                if not missing.name or missing.name.partition(".")[0] in modules:
                    raise
                # The example's own dependencies install in its image, not here.
                monkeypatch.setitem(sys.modules, missing.name, MagicMock())
        apps.update({a.slug: a for a in vars(module).values() if isinstance(a, lazycloud.App)})
    assert apps, "the README's modules define no App"
    for app in apps.values():
        assert app.deployment_manifest().workloads, f"app {app.slug} exports no workloads"


@pytest.mark.parametrize("project", shipped("go").values(), ids=shipped("go"))
def test_every_go_example_compiles_and_defines_what_its_readme_runs(
    project: ExampleProject, tmp_path: Path
) -> None:
    write_projects({tmp_path: project})

    def go(*arguments: str, **variables: str) -> None:
        subprocess.run(
            ["go", *arguments], cwd=tmp_path, env={**os.environ, **variables}, check=True
        )

    # The pinned SDK is not published yet when a change to it is tested.
    go("mod", "edit", f"-replace=github.com/AmbientWare/lazycloud-go={REPOSITORY / 'go'}")
    go("mod", "tidy")
    described = tmp_path / "described.json"
    for target in readme_targets(project):
        package, _, workload = target.partition(":")
        go("run", package, CGO_ENABLED="0", LAZYCLOUD_DESCRIBE=str(described))
        apps = json.loads(described.read_text(encoding="utf-8"))["apps"]
        names = {item["spec"]["name"] for app in apps for item in app["workloads"]}
        assert names, f"{package} defines no workloads"
        assert not workload or workload in names, f"{package} defines no {workload}"
