from __future__ import annotations

import os
import subprocess
import sys
from pathlib import Path

import pytest

LAZYCLOUD = Path(sys.executable).parent / "lazycloud"


@pytest.mark.parametrize(
    ("uv", "printed"),
    [
        pytest.param('echo "$@"', "run --project {project} lazycloud", id="project-with-the-sdk"),
        pytest.param(
            f'shift 4; exec "{LAZYCLOUD}" "$@"',
            "which does not have the LazyCloud SDK",
            id="project-without-the-sdk",
        ),
    ],
)
def test_the_global_cli_loads_a_python_program_with_its_projects_cli(
    tmp_path: Path, uv: str, printed: str
) -> None:
    project, programs = tmp_path / "project", tmp_path / "bin"
    project.mkdir()
    programs.mkdir()
    (project / "pyproject.toml").write_text('[project]\nname = "shop"\nversion = "1"\n')
    (project / "app.py").write_text("import a_package_only_the_project_has\n")
    (programs / "uv").write_text(f"#!/bin/sh\n{uv}\n")
    (programs / "uv").chmod(0o755)

    ran = subprocess.run(
        [LAZYCLOUD, "deploy", "app.py:hello", "--diff"],
        cwd=project,
        env={
            "HOME": str(tmp_path),
            "PATH": f"{programs}{os.pathsep}/usr/bin{os.pathsep}/bin",
            "UV_TOOL_DIR": str(Path(sys.prefix).parent),
        },
        capture_output=True,
        text=True,
    )

    output = " ".join((ran.stdout + ran.stderr).replace("│", " ").split())
    assert printed.format(project=project) in output
    assert ("deploy app.py:hello --diff" in output) is ("{project}" in printed)
