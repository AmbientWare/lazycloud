from __future__ import annotations

import json
from pathlib import Path
from typing import Any

import pytest
from lazycloud.cli.main import start
from lazycloud.exceptions import DeploymentNotFoundError
from lazycloud.session.deployment import DeploymentClient

from tests.api_server import (
    TEAM,
    ApiRequest,
    FakeApi,
    Reply,
    error_reply,
    json_reply,
    serve_deployment,
)
from tests.cli import invoke_cli
from tests.project import import_project
from tests.records import NOW, RELEASE_ID, record_id, task_record, workload_record

pytestmark = pytest.mark.usefixtures("isolated_imports")

WORKLOAD_ID = "0192f0a0-0000-7000-8000-0000000000b1"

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


def test_deployment_references_resolve_names_and_versions(fake_api: FakeApi) -> None:
    @fake_api.route("GET", f"{TEAM}/workloads")
    def workloads(request: ApiRequest) -> Reply:
        key = request.query.get("name", request.query.get("id", [""]))[0]
        matches = {
            "summarize_sales": [workload_record(WORKLOAD_ID, "summarize_sales")],
            WORKLOAD_ID: [workload_record(WORKLOAD_ID, "summarize_sales")],
            "shared": [
                workload_record(WORKLOAD_ID, "shared"),
                workload_record(WORKLOAD_ID, "shared", app="billing"),
            ],
        }
        return json_reply({"workloads": matches.get(key, [])})

    workload = f"{TEAM}/apps/reports/workloads/function/summarize_sales"
    started = f"{workload}/start"
    fake_api.route("POST", started)(
        lambda _: json_reply(workload_record(WORKLOAD_ID, "summarize_sales"))
    )
    fake_api.route("POST", f"{workload}/stop")(
        lambda _: json_reply(workload_record(WORKLOAD_ID, "summarize_sales", state="stopped"))
    )
    fake_api.route("DELETE", workload)(
        lambda _: json_reply(workload_record(WORKLOAD_ID, "summarize_sales", state="deleted"))
    )

    start = invoke_cli("deployment", "start", "summarize_sales-v2")
    by_id = invoke_cli("deployment", "stop", WORKLOAD_ID)
    ambiguous = invoke_cli("deployment", "stop", "shared")
    missing = invoke_cli("deployment", "stop", "absent")
    one_version = invoke_cli("deployment", "delete", "summarize_sales-v2")
    delete = invoke_cli("--json", "deployment", "delete", "summarize_sales")

    assert start.exit_code == 0, start.output
    assert fake_api.calls("POST", started)[0].json() == {"version": 2}
    assert by_id.exit_code == 0, by_id.output
    assert ambiguous.exit_code != 0
    assert missing.exit_code != 0
    assert len(fake_api.calls("POST", f"{workload}/stop")) == 1
    assert one_version.exit_code != 0
    assert json.loads(delete.stdout) == {"deployment_id": "summarize_sales", "deleted": True}
    assert len(fake_api.calls("DELETE", workload)) == 1


def test_a_versioned_name_calls_that_version_and_a_version_that_is_not_there_is_named(
    fake_api: FakeApi,
) -> None:
    @fake_api.route("GET", f"{TEAM}/workloads")
    def workloads(request: ApiRequest) -> Reply:
        found = request.query["name"] == ["forecast"]
        return json_reply(
            {"workloads": [workload_record(WORKLOAD_ID, "forecast")] if found else []}
        )

    workload = f"{TEAM}/apps/reports/workloads/function/forecast"

    @fake_api.route("GET", workload)
    def version(request: ApiRequest) -> Reply:
        if request.query["version"] != ["2"]:
            return error_reply("not_found", "no such version", 404)
        spec: dict[str, object] = {
            "kind": "function",
            "name": "forecast",
            "source": {"sha256": "0" * 64},
            "image": {},
            "resources": {"cpu_millis": 125, "memory_mib": 128},
        }
        release: dict[str, object] = {
            "id": RELEASE_ID,
            "name": "forecast",
            "version": 2,
            "created_at": NOW,
            "spec": spec,
        }
        return json_reply(
            {"workload": workload_record(WORKLOAD_ID, "forecast"), "release": release}
        )

    fake_api.route("POST", f"{workload}/tasks")(
        lambda _: json_reply({"tasks": [task_record(record_id(9))]}, 201)
    )
    deployments = DeploymentClient()

    deployments.submit("forecast-v2", 3)
    deployments.submit("forecast", 3)

    sent = [call.json().get("release_id") for call in fake_api.calls("POST", f"{workload}/tasks")]
    assert sent == [RELEASE_ID, None]
    with pytest.raises(DeploymentNotFoundError, match="version 9"):
        deployments.get("forecast-v9")


REFUSALS = [
    {
        "kind": "function",
        "name": "forecast",
        "gate": "region_selection",
        "message": "the Free plan does not include region or availability zone selection",
        "remedy": "upgrade to Team",
    },
    {
        "kind": "function",
        "name": "forecast",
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
        (("deploy", "reports.py", "--diff"), "plan"),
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
        assert json.loads(captured.err.splitlines()[-1])["error"]["refusals"] == REFUSALS
    if refused_at == "plan":
        assert [request.path for request in fake_api.requests] == [
            f"{TEAM}/apps/reports/deployment-plan"
        ]
