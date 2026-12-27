from __future__ import annotations

import json
from dataclasses import dataclass, field
from datetime import UTC, datetime, timedelta

import pytest
from lazycloud.cli.components.errors import ClientError
from lazycloud.self_update import installed_version

from tests.api_server import TEAM, ApiRequest, FakeApi, Reply, error_reply, json_reply
from tests.cli import invoke_cli, invoke_json
from tests.records import (
    IMAGE_ID,
    NOW,
    RELEASE_ID,
    app_record,
    container_record,
    image_record,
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
        "deployment_id": WORKLOAD_ID,
        "name": "box",
        "app": "tools",
        "ssh_command": "lazycloud devbox box ssh",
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
    "deployment_id": WORKLOAD_ID,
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
        ("app", "list", "--inactive"),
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
        ("deployment", "scale", "web", "--containers", "2"),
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
        ("task", "stop", TASK_ID),
        "POST",
        f"{TEAM}/tasks/stop",
        {"stopped": [TASK_ID], "skipped": []},
        body={"task_ids": [TASK_ID]},
    ),
    Command(
        ("task", "rerun", TASK_ID),
        "POST",
        f"{TEAM}/tasks/{TASK_ID}/rerun",
        task_record(record_id(9)),
    ),
    Command(
        ("task", "logs", TASK_ID, "--limit", "2"),
        "GET",
        f"{TEAM}/tasks/{TASK_ID}/logs",
        ndjson(log_record(TASK_ID, 4, "line four")),
        query={"tail": ["2"]},
    ),
    Command(
        ("logs", "--task-id", TASK_ID, "--follow", "-n", "10"),
        "GET",
        f"{TEAM}/tasks/{TASK_ID}/logs",
        ndjson(log_record(TASK_ID, 1, "first")),
        query={"tail": ["10"], "follow": ["true"]},
    ),
    Command(
        ("logs", "--deployment", "web", "-n", "10"),
        "GET",
        f"{WEB}/output",
        ndjson({"id": 7, "stream": "stdout", "data": "serving", "time": NOW}),
        query={"tail": ["10"]},
        reads={f"{TEAM}/workloads": {"workloads": [WEB_POD]}},
    ),
    Command(
        ("logs", "--container-id", CONTAINER_ID, "-n", "10"),
        "GET",
        f"{BOX}/output",
        ndjson({"id": 7, "stream": "stdout", "data": "serving", "time": NOW}),
        query={"tail": ["10"]},
        reads={BOX: container_record(CONTAINER_ID, RELEASE_ID, "ready", kind="pod")},
    ),
    Command(
        ("logs", "--container-id", CONTAINER_ID, "-n", "10"),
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
    ),
    Command(
        ("container", "checkpoint", CONTAINER_ID, "--checkpoint-id", SNAPSHOT_ID),
        "POST",
        f"{BOX}/snapshots",
        SNAPSHOT,
        body={"snapshot_id": SNAPSHOT_ID},
    ),
    Command(
        ("container", "delete-checkpoint", SNAPSHOT_ID, "--yes"),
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
        ("devbox", "box", "stop"),
        "POST",
        f"{DEVBOX}/stop",
        _devbox("stopped"),
        reads={f"{TEAM}/ssh/hosts": {"hosts": [DEVBOX_HOST]}, DEVBOX: _devbox("starting")},
    ),
    Command(
        ("ls", "lazycloud://myvol/subdir"),
        "GET",
        f"{TEAM}/volumes/myvol/files",
        VOLUME_FILES,
        query={"path": ["subdir"]},
    ),
    Command(
        (
            "webhook",
            "add",
            "https://hooks.example.com/a",
            "--event",
            "task.failed",
            "--event",
            "workload.deployed",
            "--app",
            "tools",
            "--app",
            "reports",
            "--disabled",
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
        ("machine", "update", "gpu-1", "--workspaces", "dev, team", "--workspaces", "dev"),
        "PATCH",
        "/v1/machines/gpu-1",
        machine_record(MACHINE_ID, "gpu-1"),
        body={"workspaces": ["dev", "team"]},
    ),
    Command(("machine", "remove", MACHINE_ID, "--yes"), "DELETE", f"/v1/machines/{MACHINE_ID}"),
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
    assert {name: request.query[name] for name in command.query} == command.query


@pytest.mark.parametrize(
    "command",
    [
        ("deployment", "stop", "web"),
        ("deployment", "start", "web"),
        ("deployment", "scale", "web", "--containers", "2"),
        ("deployment", "delete", "web"),
        ("logs", "--deployment", "web"),
    ],
    ids=lambda command: " ".join(command[:2]),
)
def test_a_deployment_command_takes_the_app_when_several_apps_share_the_name(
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

    fake_api.route("POST", f"{WEB}/(stop|start|scale)")(lambda _: json_reply(WEB_POD))
    fake_api.route("DELETE", WEB)(lambda _: json_reply(WEB_POD))
    fake_api.route("GET", f"{WEB}/output")(
        lambda _: (200, {}, ndjson({"id": 7, "stream": "stdout", "data": "serving", "time": NOW}))
    )

    ambiguous = invoke_cli("--json", *command)
    by_id = [WORKLOAD_ID if part == "web" else part for part in command]
    wrong_app = invoke_cli("--json", *by_id, "--app", "site")
    named = invoke_cli("--json", *command, "--app", "tools")

    assert ambiguous.exit_code != 0
    assert wrong_app.exit_code != 0
    assert named.exit_code == 0, named.output


def test_version_prints_the_installed_version() -> None:
    result = invoke_cli("--version")

    assert result.exit_code == 0, result.output
    assert installed_version() in result.stdout


def test_rm_fails_when_nothing_is_at_the_path(fake_api: FakeApi) -> None:
    fake_api.route("DELETE", f"{TEAM}/volumes/myvol/files")(
        lambda request: json_reply({"removed": []})
    )

    result = invoke_cli("--json", "rm", "lazycloud://myvol/missing.txt")

    assert isinstance(result.exception, ClientError)
    assert result.exception.details.type == "not_found"


def test_machine_list_says_how_long_an_offline_machine_has_been_quiet(fake_api: FakeApi) -> None:
    quiet: dict[str, object] = {
        **machine_record(MACHINE_ID, "audit-j-1"),
        "lifecycle": "offline",
        "connected": False,
        "schedulable": False,
        "last_seen_at": (datetime.now(UTC) - timedelta(minutes=2, seconds=5)).isoformat(),
    }
    fake_api.route("GET", f"{TEAM}/machines")(
        lambda request: json_reply({"machines": [quiet, machine_record(MACHINE_ID, "gpu-1")]})
    )

    rows = invoke_cli("machine", "list").stdout.splitlines()

    assert any("audit-j-1" in row and "offline 2m" in row for row in rows)
    assert any("gpu-1" in row and "ready" in row and "offline" not in row for row in rows)


def test_machine_list_shows_the_architecture_a_machine_joined_with(fake_api: FakeApi) -> None:
    fake_api.route("GET", f"{TEAM}/machines")(
        lambda request: json_reply(
            {
                "machines": [
                    machine_record(MACHINE_ID, "pi", architecture="arm64"),
                    machine_record(MACHINE_ID, "waiting"),
                ]
            }
        )
    )

    rows = invoke_cli("machine", "list").stdout.splitlines()

    assert any("pi" in row and "arm64" in row for row in rows)
    assert not any("waiting" in row and ("arm64" in row or "amd64" in row) for row in rows)


@pytest.mark.parametrize("command", ["status", "start", "stop"])
def test_a_devbox_command_on_a_stopped_deployment_says_it_is_stopped(
    fake_api: FakeApi, command: str
) -> None:
    fake_api.route("GET", f"{TEAM}/ssh/hosts")(lambda request: json_reply({"hosts": []}))
    stopped = workload_record(WORKLOAD_ID, "box", app="tools", kind="pod", state="stopped")
    fake_api.route("GET", f"{TEAM}/workloads")(lambda request: json_reply({"workloads": [stopped]}))

    result = invoke_cli("devbox", "box", command)

    assert isinstance(result.exception, ClientError)
    assert result.exception.details.type == "pod_stopped"


def test_a_devbox_command_on_a_pod_of_a_paused_app_names_the_command_that_resumes_it(
    fake_api: FakeApi,
) -> None:
    fake_api.route("GET", f"{TEAM}/ssh/hosts")(lambda request: json_reply({"hosts": []}))
    paused = workload_record(WORKLOAD_ID, "box", app="tools", kind="pod", state="paused")
    fake_api.route("GET", f"{TEAM}/workloads")(lambda request: json_reply({"workloads": [paused]}))

    result = invoke_cli("devbox", "box", "status")

    assert isinstance(result.exception, ClientError)
    assert result.exception.details.type == "pod_paused"
    assert "`lazycloud app resume tools`" in str(result.exception)


def test_disk_list_prints_every_name_whole_in_a_narrow_terminal(fake_api: FakeApi) -> None:
    def disk(index: int, name: str) -> dict[str, object]:
        return {
            "id": record_id(index),
            "name": name,
            "size_bytes": 10 * 1024**3,
            "stored_bytes": 1024**3,
            "generation": 3,
            "status": "detached",
            "failure": {
                "operation": "release",
                "message": "the host went away before the disk was saved",
                "failed_at": NOW,
            },
            "created_at": NOW,
            "updated_at": NOW,
        }

    names = ["audit-d-box", "audit-d-box2", "audit-d-box3"]
    fake_api.route("GET", f"{TEAM}/disks")(
        lambda request: json_reply(
            {"disks": [disk(index, name) for index, name in enumerate(names)]}
        )
    )

    rows = invoke_cli("disk", "list").stdout.splitlines()

    assert [name for name in names if any(name in row.split() for row in rows)] == names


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
        ({"kind": "endpoint", "exit_code": 0}, 0),
        ({"stop_reason": "crashed"}, 1),
    ],
    ids=["command succeeded", "command failed", "endpoint", "crashed"],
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

    line: dict[str, object] = {"id": 1, "stream": "stdout", "data": "serving", "time": NOW}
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


def test_image_list_follows_pages_and_shows_each_image_whole(fake_api: FakeApi) -> None:
    published = "img_" + "f" * 24
    filesystem = image_record(ready=True, image_id=published, kind="filesystem")

    def page(request: ApiRequest) -> Reply:
        if request.query.get("cursor") == ["next"]:
            return json_reply({"images": [filesystem]})
        return json_reply({"images": [image_record(ready=False)], "next_cursor": "next"})

    fake_api.route("GET", f"{TEAM}/images")(page)

    rows = [row.split() for row in invoke_cli("image", "list").stdout.splitlines()]

    assert [row for row in rows if IMAGE_ID in row and "built" in row and "not" in row]
    assert [row for row in rows if published in row and "filesystem" in row]


def test_image_delete_asks_first_and_deletes_once_confirmed(fake_api: FakeApi) -> None:
    fake_api.route("DELETE", f"{TEAM}/images/{IMAGE_ID}")(lambda request: (204, {}, b""))

    blank = invoke_cli("image", "delete", "", "-y")
    assert blank.exit_code != 0
    assert not fake_api.requests

    unconfirmed = invoke_cli("image", "delete", IMAGE_ID)

    assert isinstance(unconfirmed.exception, ClientError)
    assert unconfirmed.exception.details.type == "confirmation_required"
    assert fake_api.calls("DELETE", f"{TEAM}/images/{IMAGE_ID}") == []
    assert invoke_json("image", "delete", IMAGE_ID, "-y") == {"id": IMAGE_ID, "deleted": True}
    assert fake_api.calls("DELETE", f"{TEAM}/images/{IMAGE_ID}")


def test_image_delete_reports_what_still_uses_the_image(fake_api: FakeApi) -> None:
    in_use = f"image {IMAGE_ID} is used by function resize in app thumbs"
    fake_api.route("DELETE", f"{TEAM}/images/{IMAGE_ID}")(
        lambda request: error_reply("conflict", in_use, 409)
    )

    refused = invoke_cli("image", "delete", IMAGE_ID, "-y")

    assert refused.exit_code != 0
    assert in_use in str(refused.exception)
