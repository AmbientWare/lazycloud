from __future__ import annotations

import json
from dataclasses import dataclass, field

import pytest
from lazycloud.cli.components.errors import ClientError

from tests.api_server import TEAM, ApiRequest, FakeApi, Reply, json_reply
from tests.cli import invoke_cli
from tests.databases_api import DATABASES, OPTIONS, credential_record, database_record
from tests.records import (
    NOW,
    RELEASE_ID,
    app_record,
    container_record,
    log_record,
    machine_record,
    ndjson,
    record_id,
    task_record,
    workload_record,
)

APP_ID = record_id(1)
TASK_ID = record_id(2)
CONTAINER_ID = record_id(3)
SNAPSHOT_ID = record_id(4)
WORKLOAD_ID = record_id(5)
MACHINE_ID = record_id(6)
ARTIFACT_ID = record_id(10)
BACKUP_ID = record_id(11)
ACCOUNT = "123456789012"
ROLE = "arn:aws:iam::123456789012:role/platform-management"
BOX = f"{TEAM}/containers/{CONTAINER_ID}"
WEB = f"{TEAM}/apps/tools/workloads/pod/web"
DEVBOX = f"{TEAM}/apps/tools/workloads/pod/box/devbox"
AWS = "/v1/aws-connection"
HOST_KEY = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl"


def _connection(phase: str, **extra: object) -> dict[str, object]:
    return {
        "id": record_id(7),
        "account_id": ACCOUNT,
        "phase": phase,
        "revision": 2,
        "hosts_workloads": phase == "ready",
        "can_manage_existing_capacity": phase == "ready",
        "available_actions": [],
        "detail": "",
        "created_at": NOW,
        "updated_at": NOW,
        **extra,
    }


def _devbox(state: str) -> dict[str, object]:
    return {
        "workload_id": WORKLOAD_ID,
        "name": "box",
        "app": "tools",
        "ssh_command": "lazycloud ssh box",
        "ssh_host": "lazycloud-team-tools-box",
        "state": state,
        "phase": state,
        "open_connections": 0,
    }


WEB_POD = workload_record(WORKLOAD_ID, "web", app="tools", kind="pod")
DEVBOX_HOST: dict[str, object] = {
    "app": "tools",
    "pod": "box",
    "role": "devbox",
    "workload_id": WORKLOAD_ID,
    "alias": "lazycloud-team-tools-box",
    "host_public_key": HOST_KEY,
}
SNAPSHOT: dict[str, object] = {
    "id": SNAPSHOT_ID,
    "container_id": CONTAINER_ID,
    "release_id": RELEASE_ID,
    "state": "available",
    "created_at": NOW,
}
WEBHOOK: dict[str, object] = {
    "id": record_id(8),
    "url": "https://hooks.example.com/a",
    "events": ["task.failed", "workload.deployed"],
    "description": "",
    "enabled": False,
    "apps": ["tools", "reports"],
    "created_at": NOW,
}
VOLUME_FILES: dict[str, object] = {
    "files": [{"path": "subdir/a.txt", "is_dir": False, "size_bytes": 3}]
}
ORDERS = database_record("orders")
ORDERS_PATH = f"{DATABASES}/{ORDERS['id']}"
ORDERS_LISTED: dict[str, object] = {DATABASES: {"databases": [ORDERS]}}
AUTHORIZATION: dict[str, object] = {
    "connection": _connection("awaiting_authorization"),
    "authorization": {"external_id": "customer-test-external-id-0123456789abcdef"},
}


@dataclass(frozen=True)
class Command:
    """A CLI invocation, the request it must send and the replies it reads on the way."""

    argv: tuple[str, ...]
    method: str
    path: str
    reply: object = None
    body: object = None
    query: dict[str, list[str]] = field(default_factory=dict)
    reads: dict[str, object] = field(default_factory=dict)


COMMANDS = [
    Command(
        ("app", "list", "--state", "paused"),
        "GET",
        f"{TEAM}/apps",
        {"apps": [app_record(APP_ID, state="paused")]},
        query={"state": ["paused"]},
    ),
    Command(
        ("app", "pause", "reports"),
        "PATCH",
        f"{TEAM}/apps/reports",
        app_record(APP_ID, state="paused"),
        body={"paused": True},
    ),
    Command(
        ("app", "resume", "reports"),
        "PATCH",
        f"{TEAM}/apps/reports",
        app_record(APP_ID),
        body={"paused": False},
    ),
    Command(
        ("app", "delete", "reports", "--yes"),
        "DELETE",
        f"{TEAM}/apps/reports",
        app_record(APP_ID, state="deleted"),
    ),
    Command(
        ("workload", "scale", "web", "--containers", "2"),
        "POST",
        f"{WEB}/scale",
        WEB_POD,
        body={"containers": 2},
        reads={f"{TEAM}/workloads": {"workloads": [WEB_POD]}},
    ),
    Command(
        ("task", "list", "--app", "reports"),
        "GET",
        f"{TEAM}/tasks",
        {"tasks": [task_record(TASK_ID, "running")]},
        query={"app": ["reports"]},
    ),
    Command(
        ("task", "cancel", TASK_ID, record_id(9)),
        "POST",
        f"{TEAM}/tasks/cancel",
        {"cancelled": [TASK_ID], "skipped": [record_id(9)]},
        body={"task_ids": [TASK_ID, record_id(9)]},
        reads={f"{TEAM}/tasks/{record_id(9)}": task_record(record_id(9), "succeeded")},
    ),
    Command(
        ("task", "rerun", TASK_ID),
        "POST",
        f"{TEAM}/tasks/{TASK_ID}/rerun",
        task_record(record_id(9)),
    ),
    Command(
        ("task", "logs", TASK_ID, "--tail", "2"),
        "GET",
        f"{TEAM}/tasks/{TASK_ID}/logs",
        ndjson(log_record(TASK_ID, 4, "line four")),
        query={"tail": ["2"]},
    ),
    Command(
        ("task", "logs", TASK_ID, "--follow", "-n", "10"),
        "GET",
        f"{TEAM}/tasks/{TASK_ID}/logs",
        ndjson(log_record(TASK_ID, 1, "first")),
        query={"tail": ["10"], "follow": ["true"]},
    ),
    Command(
        ("workload", "logs", "web", "-n", "10"),
        "GET",
        f"{WEB}/output",
        ndjson(
            {
                "id": 7,
                "container_id": CONTAINER_ID,
                "stream": "stdout",
                "data": "serving",
                "time": NOW,
            }
        ),
        query={"tail": ["10"]},
        reads={f"{TEAM}/workloads": {"workloads": [WEB_POD]}},
    ),
    Command(
        ("container", "logs", CONTAINER_ID, "-n", "10"),
        "GET",
        f"{BOX}/output",
        ndjson(
            {
                "id": 7,
                "container_id": CONTAINER_ID,
                "stream": "stdout",
                "data": "serving",
                "time": NOW,
            }
        ),
        query={"tail": ["10"]},
        reads={BOX: container_record(CONTAINER_ID, RELEASE_ID, "ready", kind="pod")},
    ),
    Command(
        ("container", "logs", CONTAINER_ID, "-n", "10"),
        "GET",
        f"{BOX}/logs",
        ndjson(log_record(TASK_ID, 1, "first")),
        query={"tail": ["10"]},
        reads={BOX: container_record(CONTAINER_ID, RELEASE_ID, "ready", kind="function")},
    ),
    Command(
        ("container", "stop", CONTAINER_ID),
        "POST",
        f"{BOX}/stop",
        container_record(CONTAINER_ID, RELEASE_ID, "draining"),
        reads={BOX: container_record(CONTAINER_ID, RELEASE_ID, "ready", kind="pod")},
    ),
    Command(
        ("container", "snapshot", "create", CONTAINER_ID),
        "POST",
        f"{BOX}/snapshots",
        SNAPSHOT,
    ),
    Command(
        ("container", "snapshot", "delete", SNAPSHOT_ID, "--yes"),
        "DELETE",
        f"{TEAM}/memory-snapshots/{SNAPSHOT_ID}",
    ),
    Command(
        ("devbox", "list", "--limit", "1"),
        "GET",
        f"{TEAM}/ssh/hosts",
        {"hosts": [DEVBOX_HOST]},
        query={"role": ["devbox"], "limit": ["1"]},
    ),
    Command(
        ("devbox", "stop", "box"),
        "POST",
        f"{DEVBOX}/stop",
        _devbox("stopped"),
        reads={f"{TEAM}/ssh/hosts": {"hosts": [DEVBOX_HOST]}, DEVBOX: _devbox("starting")},
    ),
    Command(
        ("volume", "ls", "myvol/subdir"),
        "GET",
        f"{TEAM}/volumes/myvol/files",
        VOLUME_FILES,
        query={"path": ["subdir"]},
    ),
    Command(
        (
            "webhook",
            "create",
            "https://hooks.example.com/a",
            "--event",
            "task.failed",
            "--event",
            "workload.deployed",
            "--app",
            "tools",
            "--app",
            "reports",
            "--disable",
        ),
        "POST",
        f"{TEAM}/webhooks",
        WEBHOOK,
        body={
            "url": "https://hooks.example.com/a",
            "events": ["task.failed", "workload.deployed"],
            "apps": ["tools", "reports"],
            "enabled": False,
        },
    ),
    Command(
        ("compute", "status", "--workspace", "platform"),
        "GET",
        "/v1/workspaces/platform/compute",
        {
            "connection": {"account_id": ACCOUNT, "phase": "ready"},
            "instances": {"total": 3, "ready": 1, "pending": 2, "degraded": 0},
            "cost": {"hourly_micros": 340000, "currency": "USD", "estimated": True},
            "workload_count": 3,
        },
    ),
    Command(
        ("machine", "update", "gpu-1", "--workspace", "dev", "--workspace", "team"),
        "PATCH",
        "/v1/machines/gpu-1",
        machine_record(MACHINE_ID, "gpu-1"),
        body={"workspaces": ["dev", "team"]},
    ),
    Command(("machine", "delete", MACHINE_ID, "--yes"), "DELETE", f"/v1/machines/{MACHINE_ID}"),
    Command(
        ("cloud", "connect", "aws", "--account-id", ACCOUNT),
        "POST",
        AWS,
        AUTHORIZATION,
        body={"account_id": ACCOUNT},
    ),
    Command(
        ("cloud", "connect", "aws", "--account-id", ACCOUNT, "--role-arn", ROLE),
        "POST",
        AWS,
        AUTHORIZATION,
        body={"account_id": ACCOUNT, "role_arn": ROLE},
    ),
    Command(
        ("cloud", "reconnect", "--role-arn", ROLE),
        "POST",
        f"{AWS}/reconnect",
        {**AUTHORIZATION, "connection": _connection("reconnect_pending")},
        body={"role_arn": ROLE},
    ),
    Command(("cloud", "cancel-reconnect"), "DELETE", f"{AWS}/reconnect", _connection("ready")),
    Command(("cloud", "retry"), "POST", f"{AWS}/retry", _connection("action_required")),
    Command(
        ("cloud", "disconnect", "--yes"),
        "DELETE",
        AWS,
        {"connection": _connection("disconnect_draining")},
        reads={AWS: {"connection": _connection("ready")}},
    ),
    Command(
        ("task", "result", TASK_ID),
        "GET",
        f"{TEAM}/tasks/{TASK_ID}/result",
        {"value": 5},
        reads={f"{TEAM}/tasks/{TASK_ID}": task_record(TASK_ID, "succeeded")},
    ),
    Command(
        ("artifact", "list", "--task-id", TASK_ID, "--search", "plots"),
        "GET",
        f"{TEAM}/artifacts",
        {"artifacts": []},
        query={"task_id": [TASK_ID], "search": ["plots"]},
    ),
    Command(
        ("artifact", "delete", ARTIFACT_ID, "--yes"),
        "POST",
        f"{TEAM}/artifacts/delete",
        {"deleted": [ARTIFACT_ID]},
        body={"ids": [ARTIFACT_ID]},
    ),
    Command(
        (
            *("database", "create", "orders", "--engine", "postgres", "--size", "medium"),
            *("--disk", "50Gi", "--high-availability", "--public"),
        ),
        "POST",
        DATABASES,
        ORDERS,
        body={
            "name": "orders",
            "engine": "postgres",
            "size": "medium",
            "disk_gib": 50,
            "high_availability": True,
            "public": True,
        },
        reads={f"{DATABASES}/options": OPTIONS.model_dump(mode="json")},
    ),
    Command(
        ("database", "create", "queue", "--engine", "valkey", "--cache"),
        "POST",
        DATABASES,
        database_record("queue"),
        body={"name": "queue", "engine": "valkey", "size": "small", "mode": "cache"},
        reads={f"{DATABASES}/options": OPTIONS.model_dump(mode="json")},
    ),
    Command(
        (
            "database",
            "update",
            "orders",
            "--size",
            "medium",
            "--disk",
            "50Gi",
            "--disk-limit",
            "200Gi",
        ),
        "PATCH",
        ORDERS_PATH,
        ORDERS,
        body={
            "size": "medium",
            "disk_gib": 50,
            "disk_auto_grow": True,
            "disk_auto_grow_limit_gib": 200,
        },
        reads=ORDERS_LISTED,
    ),
    Command(
        ("database", "update", "orders", "--no-auto-grow", "--no-high-availability", "--no-public"),
        "PATCH",
        ORDERS_PATH,
        ORDERS,
        body={"disk_auto_grow": False, "high_availability": False, "public": False},
        reads=ORDERS_LISTED,
    ),
    Command(
        ("database", "update", "orders", "--major-version", "19"),
        "PATCH",
        ORDERS_PATH,
        ORDERS,
        body={"major_version": 19},
        reads=ORDERS_LISTED,
    ),
    Command(
        ("database", "delete", "orders", "--yes"),
        "DELETE",
        ORDERS_PATH,
        {},
        query={"final_backup": []},
        reads=ORDERS_LISTED,
    ),
    Command(
        ("database", "delete", "orders", "--yes", "--no-final-backup"),
        "DELETE",
        ORDERS_PATH,
        {},
        query={"final_backup": ["false"]},
        reads=ORDERS_LISTED,
    ),
    Command(
        ("database", "credential", "create", "orders", "reports", "--access", "read_only"),
        "POST",
        f"{ORDERS_PATH}/credentials",
        credential_record("reports"),
        body={"name": "reports", "access": "read_only"},
        reads=ORDERS_LISTED,
    ),
    Command(
        ("database", "backup", "restore", BACKUP_ID, "orders"),
        "POST",
        DATABASES,
        ORDERS,
        body={"name": "orders", "size": "small", "restore_from": BACKUP_ID},
        reads={f"{DATABASES}/options": OPTIONS.model_dump(mode="json")},
    ),
    Command(("cloud", "forget", "--yes"), "POST", f"{AWS}/forget", {"left_in_aws": []}),
]


def _reply(payload: object) -> Reply:
    if payload is None:
        return 204, {}, b""
    if isinstance(payload, bytes):
        return 200, {}, payload
    return json_reply(payload)


@pytest.mark.parametrize("command", COMMANDS, ids=lambda command: " ".join(command.argv[:3]))
def test_a_command_sends_the_request_it_names(fake_api: FakeApi, command: Command) -> None:
    for path, payload in command.reads.items():
        fake_api.route("GET", path)(lambda _, payload=payload: _reply(payload))
    fake_api.route(command.method, command.path)(lambda _: _reply(command.reply))

    result = invoke_cli("--json", *command.argv)

    assert result.exit_code == 0, result.output
    (request,) = fake_api.calls(command.method, command.path)
    if command.body is None:
        assert not request.body
    else:
        assert request.json() == command.body
    assert {name: request.query.get(name, []) for name in command.query} == command.query


def test_a_stop_of_several_containers_stops_none_when_one_is_missing(fake_api: FakeApi) -> None:
    fake_api.route("GET", BOX)(
        lambda _: json_reply(container_record(CONTAINER_ID, RELEASE_ID, "ready", kind="pod"))
    )

    result = invoke_cli("container", "stop", CONTAINER_ID, record_id(99))

    assert result.exit_code != 0
    assert not fake_api.calls("POST", f"{BOX}/stop")


@pytest.mark.parametrize("width", ["", "80"], ids=["redirected", "narrow"])
def test_a_list_shows_whole_ids(
    fake_api: FakeApi, monkeypatch: pytest.MonkeyPatch, width: str
) -> None:
    if width:
        monkeypatch.setenv("COLUMNS", width)
    listed = workload_record(
        WORKLOAD_ID, "nightly-report", url="https://nightly-report.example.com/v1"
    )
    fake_api.route("GET", f"{TEAM}/workloads")(lambda _: json_reply({"workloads": [listed]}))

    result = invoke_cli("workload", "list")

    assert WORKLOAD_ID in result.output


@pytest.mark.parametrize(
    "command",
    [("workload", "delete", "web", "--yes"), ("workload", "logs", "web")],
    ids=["delete", "logs"],
)
def test_a_workload_command_takes_the_app_when_several_apps_share_the_name(
    fake_api: FakeApi, command: tuple[str, ...]
) -> None:
    pods = [WEB_POD, workload_record(record_id(9), "web", app="site", kind="pod")]

    @fake_api.route("GET", f"{TEAM}/workloads")
    def listing(request: ApiRequest) -> Reply:
        apps = request.query.get("app")
        ids = request.query.get("id")
        return json_reply(
            {
                "workloads": [
                    pod
                    for pod in pods
                    if (not apps or pod["app"] in apps) and (not ids or pod["id"] in ids)
                ]
            }
        )

    fake_api.route("DELETE", WEB)(lambda _: json_reply(WEB_POD))
    fake_api.route("GET", f"{WEB}/output")(
        lambda _: (
            200,
            {},
            ndjson(
                {
                    "id": 7,
                    "container_id": CONTAINER_ID,
                    "stream": "stdout",
                    "data": "serving",
                    "time": NOW,
                }
            ),
        )
    )

    ambiguous = invoke_cli("--json", *command)
    by_id = [WORKLOAD_ID if part == "web" else part for part in command]
    wrong_app = invoke_cli("--json", *by_id, "--app", "site")
    named = invoke_cli("--json", *command, "--app", "tools")

    assert ambiguous.exit_code != 0
    assert wrong_app.exit_code != 0
    assert named.exit_code == 0, named.output


def test_cancelling_an_unknown_task_fails_after_the_others_are_cancelled(
    fake_api: FakeApi,
) -> None:
    unknown = record_id(9)
    fake_api.route("POST", f"{TEAM}/tasks/cancel")(
        lambda _: json_reply({"cancelled": [TASK_ID], "skipped": [unknown]})
    )

    result = invoke_cli("--json", "task", "cancel", TASK_ID, unknown)

    assert result.exit_code != 0
    assert json.loads(result.stdout)["cancelled"] == [TASK_ID]
    assert unknown in str(result.exception)


@pytest.mark.parametrize(
    "arguments",
    [
        ("shell", "app:hello", "--container-id", CONTAINER_ID),
        ("task", "result", TASK_ID, "--no-wait", "--timeout", "5"),
        ("cloud", "status", "--timeout", "5"),
        ("cloud", "disconnect", "--yes", "--interval", "5"),
        ("database", "update", "orders"),
        ("database", "create", "queue", "--engine", "valkey", "--cache", "--disk-limit", "9Gi"),
        ("workspace", "rename", "new-name"),
    ],
    ids=" ".join,
)
def test_a_flag_or_argument_that_would_do_nothing_is_refused_before_any_request(
    fake_api: FakeApi, arguments: tuple[str, ...]
) -> None:
    result = invoke_cli(*arguments)

    assert result.exit_code == 2, result.output
    assert fake_api.requests == []


def test_a_list_cut_at_its_limit_says_so_beside_the_rows(fake_api: FakeApi) -> None:
    fake_api.route("GET", f"{TEAM}/tasks")(
        lambda _: json_reply(
            {"tasks": [task_record(TASK_ID), task_record(record_id(9))], "next_cursor": "next"}
        )
    )

    result = invoke_cli("--json", "task", "list", "--limit", "2")

    assert [task["id"] for task in json.loads(result.stdout)] == [TASK_ID, record_id(9)]
    assert "--limit" in result.stderr


@pytest.mark.parametrize("state", ["stopped", "paused"])
def test_a_devbox_command_on_a_workload_that_does_not_run_says_why(
    fake_api: FakeApi, state: str
) -> None:
    pod = workload_record(WORKLOAD_ID, "box", app="tools", kind="pod", state=state)
    fake_api.route("GET", f"{TEAM}/ssh/hosts")(lambda _: json_reply({"hosts": []}))
    fake_api.route("GET", f"{TEAM}/workloads")(lambda _: json_reply({"workloads": [pod]}))

    result = invoke_cli("devbox", "start", "box")

    assert isinstance(result.exception, ClientError)
    assert result.exception.details.type == f"pod_{state}"


def test_a_devbox_start_the_platform_refuses_ends_with_the_reason(fake_api: FakeApi) -> None:
    refused: dict[str, object] = {
        **_devbox("stopped"),
        "phase": "failed",
        "phase_reason": "the balance is empty",
    }
    fake_api.route("GET", f"{TEAM}/ssh/hosts")(lambda _: json_reply({"hosts": [DEVBOX_HOST]}))
    fake_api.route("POST", f"{DEVBOX}/start")(lambda _: json_reply(refused))

    result = invoke_cli("devbox", "start", "box")

    assert "the balance is empty" in str(result.exception)


@pytest.mark.parametrize(
    ("connection", "code"),
    [
        (_connection("ready"), 0),
        (
            _connection(
                "degraded",
                pending_authorization={
                    "generation": 1,
                    "authorization_mode": "managed_stack",
                    "phase": "degraded",
                    "created_at": NOW,
                    "updated_at": NOW,
                    "error_code": "assume_role_denied",
                    "error_message": "The role does not trust the platform.",
                },
            ),
            1,
        ),
    ],
    ids=["validated", "refused"],
)
def test_cloud_validate_exits_non_zero_when_aws_refuses_the_authorization(
    fake_api: FakeApi, connection: dict[str, object], code: int
) -> None:
    fake_api.route("POST", f"{AWS}/validate")(lambda _: json_reply(connection))

    result = invoke_cli("--json", "cloud", "validate")

    assert result.exit_code == code, result.output
    assert json.loads(result.stdout)["phase"] == connection["phase"]


@pytest.mark.parametrize(
    ("stopped", "code"),
    [
        ({"kind": "pod", "exit_code": 0}, 0),
        ({"kind": "pod", "exit_code": 3}, 3),
        ({"stop_reason": "crashed"}, 1),
    ],
    ids=["command succeeded", "command failed", "crashed"],
)
def test_container_attach_follows_the_container_and_exits_with_its_outcome(
    fake_api: FakeApi, stopped: dict[str, object], code: int
) -> None:
    states = iter(["ready"])

    @fake_api.route("GET", BOX)
    def container(_: ApiRequest) -> Reply:
        state = next(states, "stopped")
        extra = stopped if state == "stopped" else {"kind": stopped.get("kind", "function")}
        return json_reply(container_record(CONTAINER_ID, RELEASE_ID, state, **extra))

    line: dict[str, object] = {
        "id": 1,
        "container_id": CONTAINER_ID,
        "stream": "stdout",
        "data": "serving",
        "time": NOW,
    }
    fake_api.route("GET", f"{BOX}/output")(
        lambda _: (
            200,
            {"Content-Type": "application/x-ndjson"},
            [json.dumps(line).encode() + b"\n"],
        )
    )
    fake_api.route("GET", f"{BOX}/logs")(
        lambda _: (200, {}, ndjson(log_record(TASK_ID, 1, "task output")))
    )

    result = invoke_cli("container", "attach", CONTAINER_ID)

    assert result.exit_code == code, result.output
    assert ("serving" if stopped.get("kind") else "task output") in result.output
