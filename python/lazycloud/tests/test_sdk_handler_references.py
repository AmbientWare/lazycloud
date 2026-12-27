from __future__ import annotations

import io
import subprocess
import sys
import zipfile
from pathlib import Path

import pytest

from tests.api_server import FakeApi, serve_deployment
from tests.cli import invoke_cli
from tests.project import write_files

pytestmark = pytest.mark.usefixtures("isolated_imports")


def test_a_function_in_a_script_run_as_main_deploys_under_its_importable_module_path(
    tmp_path: Path,
) -> None:
    package = tmp_path / "pkg"
    package.mkdir()
    (package / "__init__.py").write_text("", encoding="utf-8")
    script = package / "entry.py"
    script.write_text(
        """
from lazycloud.references import dotted_reference


def fn():
    return 1


if __name__ == "__main__":
    print(dotted_reference(fn))
""",
        encoding="utf-8",
    )

    result = subprocess.run(
        [sys.executable, "pkg/entry.py"],
        cwd=tmp_path,
        capture_output=True,
        text=True,
        check=True,
    )

    assert result.stdout.strip() == "pkg.entry:fn"


@pytest.mark.parametrize(("file", "answer"), [("src/shop/api.py", 24), ("worker.py", 3)])
def test_a_project_that_keeps_its_package_under_src_loads_in_its_container_as_it_does_here(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi, file: str, answer: int
) -> None:
    project, container = tmp_path / "project", tmp_path / "container"
    (project / "src" / "shop").mkdir(parents=True)
    write_files(
        project,
        {
            "src/shop/__init__.py": "",
            "src/shop/app.py": 'import lazycloud\n\napp = lazycloud.App("shop")\n',
            "worker.py": "from shop.app import app\n\n\n"
            "@app.function()\ndef half(n: int) -> int:\n    return n // 2\n",
            "src/shop/api.py": "from shop.app import app\n\n\n"
            "@app.function()\ndef quad(n: int) -> int:\n    return 4 * n\n",
        },
    )
    monkeypatch.chdir(project)
    monkeypatch.setattr(sys, "path", [*sys.path, str(project / "src")])
    serve_deployment(fake_api, set())

    deployed = invoke_cli("deploy", file)

    assert deployed.exit_code == 0, deployed.output
    (request,) = fake_api.calls("POST", ".*/apps/shop/deployments")
    (workload,) = request.json()["workloads"]
    (upload,) = fake_api.calls("PUT", "/upload/.*")
    zipfile.ZipFile(io.BytesIO(upload.body)).extractall(container)
    path = workload["environment"]["PYTHONPATH"].replace("/workspace", str(container))
    call = (
        "from runner.handler_loading import load_handler;"
        f"print(load_handler({workload['handler']!r}).local(6))"
    )
    ran = subprocess.run(
        [sys.executable, "-c", call],
        cwd=container,
        env={"PYTHONPATH": path},
        capture_output=True,
        text=True,
        check=False,
    )
    assert ran.stdout == f"{answer}\n", ran.stderr
