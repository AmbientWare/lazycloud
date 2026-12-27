from __future__ import annotations

import sys
from pathlib import Path

import pytest

from tests.api_server import TEAM, FakeApi, serve_deployment
from tests.cli import invoke_cli
from tests.project import go_program, go_workload, import_project, write_files

pytestmark = pytest.mark.usefixtures("isolated_imports")

APPS = """\
import lazycloud

live = lazycloud.App("live")
gone = lazycloud.App("gone")


@live.function()
def job() -> int:
    return 1
"""


def test_every_app_takes_its_workloads_before_any_app_is_pruned_and_a_diff_deploys_nothing(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi
) -> None:
    import_project(tmp_path, monkeypatch, "apps", APPS)
    serve_deployment(fake_api, set())

    preview = invoke_cli("deploy", "apps.py:live", "apps.py:gone", "--diff", "--prune")

    assert preview.exit_code == 0, preview.output
    assert fake_api.calls("POST", f"{TEAM}/apps/[^/]+/deployments") == []

    result = invoke_cli("deploy", "apps.py:live", "apps.py:gone", "--prune")

    assert result.exit_code == 0, result.output
    sent = [
        (r.path.split("/")[5], r.json()["prune"], [w["name"] for w in r.json()["workloads"]])
        for r in fake_api.calls("POST", f"{TEAM}/apps/[^/]+/deployments")
    ]
    assert sent == [
        ("live", False, ["job"]),
        ("live", True, ["job"]),
        ("gone", True, []),
    ]


SHARED_APP = {
    "app_definition.py": 'from lazycloud import App\napp = App("example")\n'
    'pod = app.pod(name="worker")\n',
    "workloads.py": "from app_definition import app\nalias = app\n"
    "@app.function()\ndef hello(): return 1\n",
}
SEVERAL_APPS = {
    "several_apps.py": 'from lazycloud import App\nfirst = App("first")\nsecond = App("second")\n'
    "@second.function()\ndef job(): return 1\n"
}

BILLING = go_program(go_workload("add"), go_workload("web", "pod"), go_workload("box", "sandbox"))


@pytest.mark.parametrize(
    ("files", "target", "planned"),
    [
        pytest.param(SHARED_APP, "workloads.py", ("example", ["worker", "hello"]), id="file"),
        pytest.param(
            SHARED_APP, "workloads.py:example", ("example", ["worker", "hello"]), id="app"
        ),
        pytest.param(
            SHARED_APP,
            "workloads.py:worker",
            ("example", ["worker"]),
            id="workload-of-another-file",
        ),
        pytest.param(SEVERAL_APPS, "several_apps.py:second", ("second", ["job"]), id="one-of-two"),
        pytest.param(
            {"app.go" if name == "main.go" else name: text for name, text in BILLING.items()},
            None,
            ("billing", ["add", "web"]),
            id="app-file-by-default",
        ),
        pytest.param(BILLING, "main.go", ("billing", ["add", "web"]), id="go-package"),
        pytest.param(BILLING, "main.go:add", ("billing", ["add"]), id="go-workload"),
        pytest.param(BILLING, "main.go:missing", None, id="go-unknown"),
        pytest.param({"empty.py": "def helper(): return 1\n"}, "empty.py", None, id="no-app"),
    ],
)
def test_a_deploy_target_selects_an_app_or_a_workload_or_plans_nothing(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    fake_api: FakeApi,
    files: dict[str, str],
    target: str | None,
    planned: tuple[str, list[str]] | None,
) -> None:
    write_files(tmp_path, files)
    monkeypatch.chdir(tmp_path)
    monkeypatch.setattr(sys, "path", [str(tmp_path), *sys.path])
    serve_deployment(fake_api, set())

    result = invoke_cli("deploy", *([target] if target else []), "--diff")

    plans = [
        (r.path.split("/")[5], [item["name"] for item in r.json()["workloads"]])
        for r in fake_api.calls("POST", f"{TEAM}/apps/[^/]+/deployment-plan")
    ]
    if planned is None:
        assert result.exit_code != 0
        assert plans == []
    else:
        assert result.exit_code == 0, result.output
        assert plans == [planned]
