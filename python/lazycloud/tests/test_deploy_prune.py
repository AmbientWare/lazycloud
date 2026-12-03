from __future__ import annotations

from pathlib import Path

import pytest

from tests.api_server import TEAM, FakeApi, serve_deployment
from tests.cli import invoke_cli
from tests.project import import_project

pytestmark = pytest.mark.usefixtures("isolated_imports")

APPS = """\
import lazycloud

live = lazycloud.App("live")
gone = lazycloud.App("gone")


@live.function()
def job() -> int:
    return 1
"""


def test_every_app_takes_its_workloads_before_any_app_is_pruned(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi
) -> None:
    import_project(tmp_path, monkeypatch, "apps", APPS)
    serve_deployment(fake_api, set())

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
