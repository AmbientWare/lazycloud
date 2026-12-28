from __future__ import annotations

from pathlib import Path

import pytest
from lazycloud.abstractions.sandbox import (
    SandboxConnectionError,
    SandboxFileSystemError,
    SandboxInstance,
)
from lazycloud.clients.api import ApiClient
from lazycloud.clients.workloads import WorkloadsClient

from tests.api_server import (
    TEAM,
    TOKEN,
    ApiRequest,
    FakeApi,
    Reply,
    error_reply,
    json_reply,
    press_ctrl_c,
)
from tests.cli import invoke_cli
from tests.project import import_project
from tests.records import NOW, RELEASE_ID, container_record

pytestmark = pytest.mark.usefixtures("isolated_imports")

CONTAINER = "0192f0a0-0000-7000-8000-0000000000c1"
DEPLOYMENT = "0192f0a0-0000-7000-8000-0000000000d1"
HOST_KEY = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl"
BOX = f"{TEAM}/containers/{CONTAINER}"
WEB = f"{TEAM}/apps/tools/workloads/pod/web"

TOOLS = """\
import lazycloud

app = lazycloud.App("tools")
scratch = app.sandbox(name="scratch")
"""


def _instance(state: str = "pending", **extra: object) -> dict[str, object]:
    return {
        "id": CONTAINER,
        "release_id": RELEASE_ID,
        "app": "tools",
        "name": "scratch",
        "kind": "sandbox",
        "state": state,
        "timeout_seconds": 600,
        "created_at": NOW,
        **extra,
    }


@pytest.mark.parametrize("ending", ["ctrl-c at create", "start fails", "ctrl-c while stopping"])
def test_a_sandbox_the_client_started_and_could_not_hand_over_is_stopped(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi, ending: str
) -> None:
    tools = import_project(tmp_path, monkeypatch, "tools", TOOLS)
    tools.scratch.stub_id = RELEASE_ID

    @fake_api.route("POST", f"{TEAM}/instances")
    def create(request: ApiRequest) -> Reply:
        if ending == "ctrl-c at create":
            press_ctrl_c()
        return json_reply(_instance(), 201)

    fake_api.route("POST", f"{BOX}/connect")(
        lambda request: error_reply("conflict", "the container stopped: start_failed", 409)
    )

    @fake_api.route("POST", f"{BOX}/stop")
    def stop(request: ApiRequest) -> Reply:
        if ending == "ctrl-c while stopping":
            press_ctrl_c()
        return json_reply(container_record(CONTAINER, RELEASE_ID))

    raised = SandboxConnectionError if ending == "start fails" else KeyboardInterrupt
    with pytest.raises(raised):
        tools.scratch.create()

    assert len(fake_api.calls("POST", f"{BOX}/stop")) == 1
    if ending == "ctrl-c at create":
        assert not fake_api.calls("POST", f"{BOX}/connect")


def _sandbox(fake_api: FakeApi) -> SandboxInstance:
    client = WorkloadsClient(ApiClient(endpoint=fake_api.url, token=TOKEN), "team")
    return SandboxInstance(container_id=CONTAINER, stub_id=RELEASE_ID, client=client)


def test_a_listing_the_server_cut_short_is_an_error_and_not_a_partial_result(
    fake_api: FakeApi,
) -> None:
    fake_api.route("GET", f"{BOX}/files")(lambda _: json_reply({"files": [], "truncated": True}))

    with pytest.raises(SandboxFileSystemError):
        _sandbox(fake_api).fs.list_files("big")


DEVBOX = f"{TEAM}/apps/tools/workloads/pod/box/devbox"


def _devbox(state: str) -> dict[str, object]:
    return {
        "deployment_id": DEPLOYMENT,
        "name": "box",
        "app": "tools",
        "ssh_command": "lazycloud devbox box ssh",
        "ssh_host": "lazycloud-team-tools-box",
        "state": state,
        "phase": state,
        "open_connections": 0,
    }


@pytest.mark.parametrize(
    ("command", "states", "stops"),
    [
        pytest.param("ssh", ["stopped", "starting"], True, id="ssh, start it began"),
        pytest.param("ssh", ["running", "running"], False, id="ssh, was running"),
        pytest.param("start", ["starting"], True, id="start, while waiting"),
    ],
)
def test_ctrl_c_during_a_devbox_start_stops_only_a_start_this_command_began(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    fake_api: FakeApi,
    command: str,
    states: list[str],
    stops: bool,
) -> None:
    def interrupt(*_: object) -> int:
        raise KeyboardInterrupt

    monkeypatch.setenv("HOME", str(tmp_path))
    monkeypatch.setattr("lazycloud.cli.devbox.run_ssh", interrupt)
    if command == "start":
        monkeypatch.setattr("lazycloud.cli.devbox.time.sleep", interrupt)
    host: dict[str, object] = {
        "app": "tools",
        "pod": "box",
        "role": "devbox",
        "deployment_id": DEPLOYMENT,
        "alias": "lazycloud-team-tools-box",
        "host_public_key": HOST_KEY,
    }
    certificate: dict[str, object] = {
        "certificate": "ssh-ed25519-cert-v01@openssh.com AAAA lazycloud",
        "principal": "root",
        "expires_at": NOW,
    }
    remaining = iter(states)
    fake_api.route("GET", f"{TEAM}/ssh/hosts")(lambda _: json_reply({"hosts": [host]}))
    fake_api.route("POST", f"{TEAM}/ssh/certificates")(lambda _: json_reply(certificate, 201))
    fake_api.route("GET", DEVBOX)(lambda _: json_reply(_devbox(next(remaining, states[-1]))))
    fake_api.route("POST", f"{DEVBOX}/start")(lambda _: json_reply(_devbox("starting")))
    fake_api.route("POST", f"{DEVBOX}/stop")(lambda _: json_reply(_devbox("stopped")))

    result = invoke_cli("devbox", "box", command)

    assert result.exit_code != 0
    assert len(fake_api.calls("POST", f"{DEVBOX}/stop")) == (1 if stops else 0)
