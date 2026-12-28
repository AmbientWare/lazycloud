from __future__ import annotations

import json
from pathlib import Path
from typing import Any

import pytest
from lazycloud.cli.main import start

from tests.api_server import (
    TEAM,
    ApiRequest,
    FakeApi,
    Reply,
    json_reply,
    serve_deployment,
)
from tests.cli import invoke_cli
from tests.project import import_project

pytestmark = pytest.mark.usefixtures("isolated_imports")


REPORTS = """\
import lazycloud

app = lazycloud.App("reports")


@app.function()
def summarize_sales(values: list[int]) -> int:
    return sum(values)


@app.function()
def forecast(months: int) -> int:
    return months
"""


IN_ITS_WORKSPACE = """\
import lazycloud

lab = lazycloud.App("lab", workspace="lab")
shared = lazycloud.App("shared")


@lab.function()
def job() -> int: return 1


@shared.function()
def other() -> int: return 2
"""


@pytest.mark.parametrize(
    ("args", "reached"),
    [
        (("deploy", "apps:lab.function.job"), "lab"),
        (("deploy", "apps:shared.function.other"), "team"),
        (("deploy", "apps", "--workspace", "other"), "other"),
        (("prepare", "apps:lab.function.job"), "lab"),
        (("deploy", "apps"), None),
    ],
)
def test_a_program_goes_to_the_named_workspace_else_its_apps_else_the_profiles(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    fake_api: FakeApi,
    args: tuple[str, ...],
    reached: str | None,
) -> None:
    import_project(tmp_path, monkeypatch, "apps", IN_ITS_WORKSPACE)
    stored: set[str] = set()
    for workspace in ("lab", "team", "other"):
        serve_deployment(fake_api, stored, workspace=f"/v1/workspaces/{workspace}")

    result = invoke_cli("--json", *args)

    asked = {request.path.split("/")[3] for request in fake_api.calls("POST", "/v1/.*")}
    assert asked == ({reached} if reached else set()), result.output
    assert (result.exit_code == 0) is (reached is not None), result.output


REFUSALS = [
    {
        "kind": "function",
        "name": "forecast",
        "label": "function forecast",
        "gate": "region_selection",
        "message": "the Free plan does not include region or availability zone selection",
        "remedy": "upgrade to Team",
    },
    {
        "kind": "function",
        "name": "forecast",
        "label": "function forecast",
        "gate": "missing_secrets",
        "message": "the workspace has no secret named API_KEY",
        "remedy": "create it with `lazycloud secret create API_KEY VALUE`",
    },
]


def _refusing_plan(api: FakeApi) -> None:
    @api.route("POST", f"{TEAM}/apps/reports/deployment-plan")
    def plan(request: ApiRequest) -> Reply:
        listed: list[dict[str, Any]] = request.json()["workloads"]
        items: list[dict[str, object]] = [
            {
                "kind": "function",
                "name": item["name"],
                "action": "add",
                "versions": 0,
                **({"refusals": REFUSALS} if item["name"] == "forecast" else {}),
            }
            for item in listed
        ]
        return json_reply({"app": "reports", "prune": False, "items": items})


@pytest.mark.parametrize(
    ("args", "refused_at"),
    [
        (("deploy", "reports.py"), "plan"),
        (("--json", "deploy", "reports.py"), "plan"),
        (("run", "reports:forecast", "3"), "plan"),
        (("deploy", "reports.py"), "release"),
    ],
)
def test_a_refused_deploy_exits_1_with_every_refusal_and_a_refused_plan_builds_nothing(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    fake_api: FakeApi,
    capsys: pytest.CaptureFixture[str],
    args: tuple[str, ...],
    refused_at: str,
) -> None:
    import_project(tmp_path, monkeypatch, "reports", REPORTS)
    if refused_at == "plan":
        _refusing_plan(fake_api)
    else:
        serve_deployment(fake_api, set())
        fake_api.route("POST", f"{TEAM}/apps/reports/deployments")(
            lambda _: json_reply(
                {"code": "invalid_request", "message": "refused", "refusals": REFUSALS}, 400
            )
        )

    with pytest.raises(SystemExit) as exited:
        start(list(args))
    captured = capsys.readouterr()
    output = " ".join(line.strip("│╭╮╰╯─ ") for line in (captured.out + captured.err).splitlines())

    assert exited.value.code == 1, output
    for refusal in REFUSALS:
        assert refusal["message"] in " ".join(output.split()), output
    if "--json" in args:
        assert json.loads(captured.err.splitlines()[-1])["error"]["refusals"] == [
            {**refusal, "label": f"reports.py:11: {refusal['label']}"} for refusal in REFUSALS
        ]
    if refused_at == "plan":
        assert [request.path for request in fake_api.requests] == [
            f"{TEAM}/apps/reports/deployment-plan"
        ]
