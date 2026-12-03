from __future__ import annotations

import importlib
import re
import sys
from pathlib import Path
from unittest.mock import MagicMock

import pytest
from lazycloud.example_catalog import ExampleProject, example_catalog, write_projects

import lazycloud

DOCS = Path(__file__).resolve().parents[4] / "docs" / "examples"
DOWNLOAD = re.compile(r"lazycloud example download ([a-z][a-z0-9-]*)")
FENCE = re.compile(r"^```[\w-]+ ([^\s`]+)[^\n]*\n(.*?)^```", re.MULTILINE | re.DOTALL)
COMMAND_TARGET = re.compile(r"lazycloud (?:--json )?(?:deploy|run) ([\w.]+)")


@pytest.mark.parametrize("page", sorted(DOCS.glob("*.mdx")), ids=lambda page: page.stem)
def test_titled_code_blocks_match_the_shipped_project(page: Path) -> None:
    text = page.read_text(encoding="utf-8")
    quotes = FENCE.findall(text)
    if not quotes:
        return
    names = set(DOWNLOAD.findall(text)) - {"all"}
    assert len(names) == 1, f"{page.name} downloads more than one example: {sorted(names)}"
    project = example_catalog()[names.pop()]
    for path, body in quotes:
        assert path in project.content, f"{page.name} quotes {path}, which the project lacks"
        assert body in project.content[path].decode("utf-8"), (
            f"{page.name} quotes {path} with code that differs from the project"
        )


@pytest.mark.usefixtures("isolated_imports")
@pytest.mark.parametrize("project", example_catalog().values(), ids=lambda p: p.manifest.name)
def test_every_shipped_example_imports_and_exports_its_apps(
    project: ExampleProject, tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    write_projects({tmp_path: project})
    # `uv sync`, the first command of every README, writes the lockfile an image definition reads.
    (tmp_path / "uv.lock").write_text("version = 1\n", encoding="utf-8")
    monkeypatch.chdir(tmp_path)
    monkeypatch.setattr(sys, "path", [str(tmp_path), *sys.path])
    shipped = {Path(path).parts[0].removesuffix(".py") for path in project.content}
    for name in tuple(sys.modules):
        if name.partition(".")[0] in shipped:
            monkeypatch.delitem(sys.modules, name)

    targets = sorted(set(COMMAND_TARGET.findall(project.content["README.md"].decode("utf-8"))))
    assert targets, "the README names no module to run or deploy"
    apps: dict[str, lazycloud.App] = {}
    for target in targets:
        module = None
        while module is None:
            try:
                module = importlib.import_module(target)
            except ModuleNotFoundError as missing:
                if not missing.name or missing.name.partition(".")[0] in shipped:
                    raise
                # The example's own dependencies install in its image, not here.
                monkeypatch.setitem(sys.modules, missing.name, MagicMock())
        apps.update({a.slug: a for a in vars(module).values() if isinstance(a, lazycloud.App)})
    assert apps, f"{targets} define no App"
    for app in apps.values():
        assert app.deployment_manifest().workloads, f"app {app.slug} exports no workloads"
