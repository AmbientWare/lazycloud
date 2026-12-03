from __future__ import annotations

import json
import sys
from pathlib import Path
from typing import Any

import pytest
from lazycloud.cli.components.errors import ClientError
from lazycloud.cli.main import start
from lazycloud.session.deployment import DeploymentClient

import lazycloud
from tests.api_server import ApiRequest, FakeApi, Reply, error_reply, json_reply
from tests.cli import invoke_cli
from tests.records import NOW, app_record, container_record, log_record, ndjson, task_record

pytestmark = pytest.mark.usefixtures("isolated_imports")

TEAM = "/v1/workspaces/team"
APP_ID = "0192f0a0-0000-7000-8000-0000000000a1"
WORKLOAD_ID = "0192f0a0-0000-7000-8000-0000000000b1"
TASK_ID = "0192f0a0-0000-7000-8000-0000000000c1"
CONTAINER_ID = "0192f0a0-0000-7000-8000-0000000000d1"
RELEASE_ID = "0192f0a0-0000-7000-8000-0000000000e1"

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


def _deployment(name: str = "summarize_sales", **extra: object) -> dict[str, object]:
    return {
        "id": WORKLOAD_ID,
        "app": "reports",
        "name": name,
        "kind": "function",
        "state": "active",
        "running_containers": 0,
        "version": 3,
        "release_id": RELEASE_ID,
        "created_at": NOW,
        **extra,
    }


def test_app_commands_accept_a_name_and_report_each_outcome(fake_api: FakeApi) -> None:
    fake_api.route("GET", f"{TEAM}/apps")(
        lambda _: json_reply({"apps": [app_record(APP_ID, state="paused")]})
    )
    fake_api.route("PATCH", f"{TEAM}/apps/reports")(
        lambda request: json_reply(
            app_record(APP_ID, state="paused" if request.json()["paused"] else "active")
        )
    )
    fake_api.route("DELETE", f"{TEAM}/apps/reports")(
        lambda _: json_reply(app_record(APP_ID, state="deleted"))
    )

    listed = invoke_cli("app", "list", "--inactive")
    paused = invoke_cli("app", "pause", "reports")
    resumed = invoke_cli("app", "resume", "reports")
    deleted = invoke_cli("--json", "app", "delete", "reports")
    conflicting = invoke_cli("app", "list", "--active", "--all")

    assert listed.exit_code == 0, listed.output
    assert fake_api.calls("GET", f"{TEAM}/apps")[0].query["state"] == ["paused"]
    assert "reports" in listed.stdout and "paused" in listed.stdout
    assert "Paused reports." in paused.stdout
    assert "Resumed reports." in resumed.stdout
    assert json.loads(deleted.stdout) == {"app_id": APP_ID, "deleted": True}
    assert conflicting.exit_code != 0


def test_app_list_follows_every_page(fake_api: FakeApi) -> None:
    @fake_api.route("GET", f"{TEAM}/apps")
    def apps(request: ApiRequest) -> Reply:
        if request.query.get("cursor") == ["next"]:
            billing: dict[str, object] = {**app_record(APP_ID), "name": "billing"}
            return json_reply({"apps": [billing]})
        return json_reply({"apps": [app_record(APP_ID)], "next_cursor": "next"})

    listed = invoke_cli("--json", "app", "list")

    assert listed.exit_code == 0, listed.output
    assert [item["name"] for item in json.loads(listed.stdout)["apps"]] == ["reports", "billing"]


def test_deployment_references_resolve_names_and_versions(fake_api: FakeApi) -> None:
    @fake_api.route("GET", f"{TEAM}/workloads")
    def workloads(request: ApiRequest) -> Reply:
        key = request.query.get("name", request.query.get("id", [""]))[0]
        matches = {
            "summarize_sales": [_deployment()],
            WORKLOAD_ID: [_deployment()],
            "shared": [_deployment("shared", app="reports"), _deployment("shared", app="billing")],
        }
        return json_reply({"workloads": matches.get(key, [])})

    workload = f"{TEAM}/apps/reports/workloads/function/summarize_sales"
    started = f"{workload}/start"
    fake_api.route("POST", started)(lambda _: json_reply(_deployment()))
    fake_api.route("POST", f"{workload}/stop")(lambda _: json_reply(_deployment(state="stopped")))
    fake_api.route("DELETE", workload)(lambda _: json_reply(_deployment(state="deleted")))

    start = invoke_cli("deployment", "start", "summarize_sales-v2")
    by_id = invoke_cli("deployment", "stop", WORKLOAD_ID)
    delete = invoke_cli("--json", "deployment", "delete", "summarize_sales")
    ambiguous = invoke_cli("deployment", "stop", "shared")
    missing = invoke_cli("deployment", "stop", "absent")
    one_version = invoke_cli("deployment", "delete", "summarize_sales-v2")

    assert start.exit_code == 0, start.output
    assert "Started summarize_sales." in start.stdout
    assert fake_api.calls("POST", started)[0].json() == {"version": 2}
    assert by_id.exit_code == 0, by_id.output
    assert len(fake_api.calls("POST", f"{workload}/stop")) == 1
    assert json.loads(delete.stdout) == {"deployment_id": "summarize_sales", "deleted": True}
    assert "billing, reports" in str(ambiguous.exception)
    assert "deployment not found: absent" in str(missing.exception)
    assert one_version.exit_code != 0
    assert len(fake_api.calls("DELETE", workload)) == 1


def test_deploy_diff_previews_the_plan_without_deploying(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi
) -> None:
    (tmp_path / "reports.py").write_text(REPORTS, encoding="utf-8")
    monkeypatch.chdir(tmp_path)
    monkeypatch.setattr(sys, "path", [str(tmp_path), *sys.path])

    @fake_api.route("POST", f"{TEAM}/apps/reports/deployment-plan")
    def plan(request: ApiRequest) -> Reply:
        listed: list[dict[str, object]] = [
            {"kind": "function", "name": item["name"], "action": "add", "versions": 0}
            for item in request.json()["workloads"]
        ]
        removed: dict[str, object] = {
            "kind": "function",
            "name": "old_job",
            "action": "remove",
            "versions": 4,
        }
        return json_reply({"app": "reports", "prune": True, "items": [*listed, removed]})

    result = invoke_cli("deploy", "reports.py", "--diff", "--prune")

    assert result.exit_code == 0, result.output
    (request,) = fake_api.calls("POST", f"{TEAM}/apps/reports/deployment-plan")
    resources = {"cpu_millis": 125, "memory_mib": 128}
    assert request.json() == {
        "workloads": [
            {"kind": "function", "name": "summarize_sales", "resources": resources},
            {"kind": "function", "name": "forecast", "resources": resources},
        ],
        "prune": True,
    }
    assert "old_job" in result.stdout and "remove" in result.stdout
    assert fake_api.calls("POST", f"{TEAM}/apps/reports/deployments") == []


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
REFUSAL_LINES = [
    "function forecast: the Free plan does not include region or availability zone selection;"
    " upgrade to Team",
    "function forecast: the workspace has no secret named API_KEY;"
    " create it with `lazycloud secret create API_KEY VALUE`",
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


def run_cli(capsys: pytest.CaptureFixture[str], *args: str) -> tuple[object, list[str]]:
    with pytest.raises(SystemExit) as exited:
        start(list(args))
    captured = capsys.readouterr()
    lines = (captured.out + captured.err).splitlines()
    return exited.value.code, [line.strip("│╭╮╰╯─ ") for line in lines]


def test_a_refused_deploy_fails_before_any_build_with_one_line_per_refusal(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    fake_api: FakeApi,
    capsys: pytest.CaptureFixture[str],
) -> None:
    (tmp_path / "reports.py").write_text(REPORTS, encoding="utf-8")
    monkeypatch.chdir(tmp_path)
    monkeypatch.setattr(sys, "path", [str(tmp_path), *sys.path])
    _refusing_plan(fake_api)

    for args in (("deploy", "reports.py"), ("deploy", "reports.py", "--diff")):
        code, lines = run_cli(capsys, *args)
        assert code == 1, lines
        card = lines[
            lines.index("Deploy refused") : next(
                n for n, line in enumerate(lines) if line.startswith("Next step")
            )
        ]
        starts = [n for n, line in enumerate(card) if line.startswith("function forecast:")]
        assert len(starts) == 2, card
        refusals = [
            " ".join(card[a:b]) for a, b in zip(starts, [*starts[1:], len(card)], strict=True)
        ]
        assert refusals == REFUSAL_LINES
    assert [request.path for request in fake_api.requests] == [
        f"{TEAM}/apps/reports/deployment-plan"
    ] * 2


def test_task_commands_list_show_stop_and_report_failures(fake_api: FakeApi) -> None:
    failure = {"kind": "user_error", "type": "ValueError", "message": "no sales"}
    fake_api.route("GET", f"{TEAM}/tasks")(
        lambda _: json_reply({"tasks": [task_record(TASK_ID, "running")]})
    )
    fake_api.route("GET", f"{TEAM}/tasks/{TASK_ID}")(
        lambda _: json_reply(
            task_record(
                TASK_ID,
                "failed",
                attempts=2,
                max_attempts=3,
                container_id=CONTAINER_ID,
                failure=failure,
            )
        )
    )
    fake_api.route("POST", f"{TEAM}/tasks/stop")(
        lambda _: json_reply({"stopped": [], "skipped": [TASK_ID]})
    )
    fake_api.route("GET", f"{TEAM}/tasks/{TASK_ID}/logs")(
        lambda _: (
            200,
            {},
            ndjson(log_record(TASK_ID, 4, "line four"), log_record(TASK_ID, 5, "line five")),
        )
    )

    listed = invoke_cli("task", "list", "--app", "reports")
    shown = invoke_cli("task", "show", TASK_ID)
    stopped = invoke_cli("task", "stop", TASK_ID)
    logs = invoke_cli("task", "logs", TASK_ID, "--limit", "2")
    result = invoke_cli("task", "result", TASK_ID)

    assert listed.exit_code == 0, listed.output
    assert fake_api.calls("GET", f"{TEAM}/tasks")[0].query["app"] == ["reports"]
    assert "summarize_sales" in listed.stdout
    assert "2 of 3" in shown.stdout and "ValueError: no sales" in shown.stdout
    assert "Tasks stopped" in stopped.stdout and TASK_ID in stopped.stdout
    assert fake_api.calls("POST", f"{TEAM}/tasks/stop")[0].json() == {"task_ids": [TASK_ID]}
    assert logs.stdout == "line four\nline five\n"
    assert fake_api.calls("GET", f"{TEAM}/tasks/{TASK_ID}/logs")[0].query["tail"] == ["2"]
    assert isinstance(result.exception, ClientError)
    assert result.exception.details.type == "task_failed"
    assert result.exception.details.message == "ValueError: no sales"


def test_logs_needs_one_source_and_follows_as_ndjson(fake_api: FakeApi) -> None:
    fake_api.route("GET", f"{TEAM}/tasks/{TASK_ID}/logs")(
        lambda _: (
            200,
            {},
            ndjson(log_record(TASK_ID, 1, "[red]first[/red]"))
            + b"\n"
            + ndjson(log_record(TASK_ID, 2, "second", "stderr")),
        )
    )

    followed = invoke_cli("--json", "logs", "--task-id", TASK_ID, "--follow", "-n", "10")
    stamped = invoke_cli("logs", "--task-id", TASK_ID, "--show-timestamp")
    limited = invoke_cli("logs", "--task-id", TASK_ID, "-f", "--max-events", "1")
    both = invoke_cli("logs", "--task-id", TASK_ID, "--container-id", CONTAINER_ID)

    assert followed.exit_code == 0, followed.output
    lines = [json.loads(line) for line in followed.stdout.splitlines()]
    assert [line["data"] for line in lines] == ["[red]first[/red]", "second"]
    first_read = fake_api.calls("GET", f"{TEAM}/tasks/{TASK_ID}/logs")[0]
    assert (first_read.query["tail"], first_read.query["follow"]) == (["10"], ["true"])
    assert stamped.stdout.splitlines()[0] == "[2026-09-30T12:00:00+00:00] [red]first[/red]"
    assert limited.stdout == "[red]first[/red]\n"
    assert both.exit_code != 0


def test_container_commands_list_stop_and_attach_until_it_stops(fake_api: FakeApi) -> None:
    fake_api.route("GET", f"{TEAM}/containers")(
        lambda _: json_reply(
            {
                "containers": [
                    container_record(CONTAINER_ID, RELEASE_ID, stop_reason="out_of_memory")
                ]
            }
        )
    )
    fake_api.route("POST", f"{TEAM}/containers/{CONTAINER_ID}/stop")(
        lambda _: json_reply(container_record(CONTAINER_ID, RELEASE_ID, "draining"))
    )
    fake_api.route("GET", f"{TEAM}/containers/{CONTAINER_ID}/logs")(
        lambda _: (200, {}, ndjson(log_record(TASK_ID, 1, "loading model")))
    )
    fake_api.route("GET", f"{TEAM}/containers/{CONTAINER_ID}")(
        lambda _: json_reply(container_record(CONTAINER_ID, RELEASE_ID, stop_reason="crashed"))
    )

    listed = invoke_cli("container", "list")
    stopped = invoke_cli("container", "stop", CONTAINER_ID)
    attached = invoke_cli("container", "attach", CONTAINER_ID)
    invalid = invoke_cli("container", "stop", "not-an-id")

    assert listed.exit_code == 0, listed.output
    assert "out_of_memory" in listed.stdout and "summarize_sales" in listed.stdout
    assert "Stopped 1 container." in stopped.stdout
    assert attached.stdout.startswith("loading model\n")
    assert "Container finished" in attached.stdout and "crashed" in attached.stdout
    assert attached.exit_code == 1
    assert invalid.exit_code != 0


def test_unknown_task_ids_are_not_found(fake_api: FakeApi) -> None:
    fake_api.route("GET", f"{TEAM}/tasks/{TASK_ID}")(
        lambda _: error_reply("not_found", "no such task", 404)
    )

    result = invoke_cli("task", "show", TASK_ID)

    assert result.exit_code != 0
    assert f"task not found: {TASK_ID}" in str(result.exception)


def test_deployment_handles_submit_to_the_active_version(fake_api: FakeApi) -> None:
    fake_api.route("GET", f"{TEAM}/workloads")(lambda _: json_reply({"workloads": [_deployment()]}))
    submitted = f"{TEAM}/apps/reports/workloads/function/summarize_sales/tasks"
    fake_api.route("POST", submitted)(
        lambda _: json_reply({"tasks": [task_record(TASK_ID, "queued")]}, 201)
    )
    fake_api.route("GET", f"{TEAM}/tasks/{TASK_ID}")(
        lambda _: json_reply(task_record(TASK_ID, "succeeded"))
    )
    fake_api.route("GET", f"{TEAM}/tasks/{TASK_ID}/result")(
        lambda _: json_reply({"encoding": "json", "value": 12})
    )

    deployment = DeploymentClient().handle("summarize_sales")
    submission = deployment.submit([5, 7])

    assert isinstance(deployment, lazycloud.Deployment)
    assert (deployment.id, deployment.stub_id) == (WORKLOAD_ID, RELEASE_ID)
    assert submission.task_id == TASK_ID
    assert submission.result(wait=True) == 12
    (request,) = fake_api.calls("POST", submitted)
    assert "release_id" not in request.json()


def test_an_html_error_page_shows_as_its_status_and_origin(
    fake_api: FakeApi, capsys: pytest.CaptureFixture[str]
) -> None:
    page = b"<!DOCTYPE html><html><body>" + b"bad gateway " * 100 + b"</body></html>"
    fake_api.route("GET", f"{TEAM}/apps")(lambda _: (502, {"Content-Type": "text/html"}, page))

    code, lines = run_cli(capsys, "app", "list")
    with pytest.raises(SystemExit):
        start(["--json", "app", "list"])
    error = json.loads(capsys.readouterr().err)["error"]

    assert code == 1
    assert f"HTTP 502 from {fake_api.url}" in lines
    assert not any("html" in line for line in lines)
    assert error["message"] == f"HTTP 502 from {fake_api.url}"
