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
from tests.records import NOW, RELEASE_ID, container_record, workload_record

pytestmark = pytest.mark.usefixtures("isolated_imports")

CONTAINER = "0192f0a0-0000-7000-8000-0000000000c1"
DEPLOYMENT = "0192f0a0-0000-7000-8000-0000000000d1"
HOST_KEY = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl"
BOX = f"{TEAM}/containers/{CONTAINER}"
WEB = f"{TEAM}/apps/tools/workloads/pod/web"

TOOLS = """\
import lazycloud

app = lazycloud.App("tools")

web = app.pod(
    name="web",
    command=["python", "-m", "http.server", "8080"],
    ports={"http": 8080},
    cpu=0.5,
    memory="256Mi",
    env={"MODE": "test"},
    keep_warm=-1,
    health_check_path="/health",
    ssh=True,
    allow_list=["10.0.0.0/8"],
    docker_enabled=True,
    preemptible=False,
    checkpoint_enabled=True,
    checkpoint_readiness_path="/ready",
    checkpoint_readiness_port=8080,
)

box = app.devbox(
    "box", image=lazycloud.Image(), disk="10Gi", cpu=2, memory="4Gi", agent_harnesses=[]
)

scratch = app.sandbox(name="scratch", ports=[8000], block_network=True)
"""


def _instance(state: str = "pending", **extra: object) -> dict[str, object]:
    return {
        "id": CONTAINER,
        "release_id": RELEASE_ID,
        "app": "tools",
        "name": "scratch",
        "kind": "sandbox",
        "state": state,
        "created_at": NOW,
        **extra,
    }


def test_pod_methods_act_on_the_pod_of_their_own_app(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi
) -> None:
    tools = import_project(tmp_path, monkeypatch, "tools", TOOLS)
    pod = workload_record(DEPLOYMENT, "web", app="tools", kind="pod")
    fake_api.route("GET", f"{TEAM}/workloads")(
        lambda request: json_reply(
            {"workloads": [pod] if request.query.get("name") == ["web"] else []}
        )
    )
    for action in ("stop", "start", "scale"):
        fake_api.route("POST", f"{WEB}/{action}")(lambda request: json_reply(pod))
    fake_api.route("DELETE", WEB)(lambda request: json_reply({**pod, "state": "deleted"}))

    tools.web.scale(2)
    tools.web.pause()
    tools.web.resume(version=1)
    tools.web.delete()

    assert {tuple(r.query["app"]) for r in fake_api.calls("GET", f"{TEAM}/workloads")} == {
        ("tools",)
    }
    assert fake_api.calls("POST", f"{WEB}/scale")[0].json() == {"containers": 2}
    assert len(fake_api.calls("POST", f"{WEB}/stop")) == 1
    assert fake_api.calls("POST", f"{WEB}/start")[0].json() == {"version": 1}
    assert len(fake_api.calls("DELETE", WEB)) == 1


@pytest.mark.parametrize(
    "ending", ["ctrl-c at create", "start fails", "ctrl-c while stopping", "stop fails"]
)
def test_a_sandbox_the_client_started_and_could_not_hand_over_is_stopped(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi, ending: str
) -> None:
    tools = import_project(tmp_path, monkeypatch, "tools", TOOLS)
    tools.scratch.stub_id = RELEASE_ID

    @fake_api.route("POST", f"{TEAM}/instances")
    def create(request: ApiRequest) -> Reply:
        if ending in ("ctrl-c at create", "stop fails"):
            press_ctrl_c()
        return json_reply(_instance(), 201)

    fake_api.route("POST", f"{BOX}/connect")(
        lambda request: error_reply("conflict", "the container stopped: start_failed", 409)
    )

    @fake_api.route("POST", f"{BOX}/stop")
    def stop(request: ApiRequest) -> Reply:
        if ending in ("ctrl-c while stopping", "stop fails"):
            press_ctrl_c()
        if ending == "stop fails":
            return error_reply("internal", "termination failed", 500)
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


def test_a_truncated_sandbox_file_listing_is_an_error_not_a_partial_result(
    fake_api: FakeApi,
) -> None:
    entry: dict[str, object] = {
        "name": "a.txt",
        "mode": 0o100644,
        "size": 3,
        "mod_time": NOW,
        "owner": "0",
        "group": "0",
        "is_dir": False,
        "permissions": 0o644,
    }
    fake_api.route("GET", f"{BOX}/files")(
        lambda request: json_reply(
            {"files": [entry], "truncated": request.query["path"] == ["big"]}
        )
    )
    sandbox = _sandbox(fake_api)

    assert [item.name for item in sandbox.fs.list_files("data")] == ["a.txt"]
    with pytest.raises(SandboxFileSystemError):
        sandbox.fs.list_files("big")


def _host(pod: str = "box", role: str = "devbox") -> dict[str, object]:
    return {
        "app": "tools",
        "pod": pod,
        "role": role,
        "deployment_id": DEPLOYMENT,
        "alias": f"lazycloud-team-tools-{pod}",
        "host_public_key": HOST_KEY,
    }


BOX_DEVBOX = f"{TEAM}/apps/tools/workloads/pod/box/devbox"


def _devbox(state: str, phase: str, **extra: object) -> dict[str, object]:
    return {
        "deployment_id": DEPLOYMENT,
        "name": "box",
        "app": "tools",
        "ssh_command": "lazycloud devbox box ssh",
        "ssh_host": "lazycloud-team-tools-box",
        "state": state,
        "phase": phase,
        "open_connections": 0,
        **extra,
    }


def _serve_devbox(fake_api: FakeApi, *reads: dict[str, object]) -> None:
    remaining = list(reads)
    fake_api.route("GET", f"{TEAM}/ssh/hosts")(lambda request: json_reply({"hosts": [_host()]}))
    fake_api.route("GET", BOX_DEVBOX)(
        lambda request: json_reply(remaining.pop(0) if len(remaining) > 1 else remaining[0])
    )
    fake_api.route("POST", f"{BOX_DEVBOX}/stop")(
        lambda request: json_reply(_devbox("stopped", "stopping"))
    )
    fake_api.route("POST", f"{BOX_DEVBOX}/start")(
        lambda request: json_reply(_devbox("stopped", "failed", failed_container_id=CONTAINER))
    )


STOPPED, STARTING, RUNNING = (
    _devbox("stopped", "stopped"),
    _devbox("starting", "pulling_image"),
    _devbox("running", "running"),
)


@pytest.mark.parametrize(
    ("command", "interrupted", "before", "after", "stops"),
    [
        pytest.param("ssh", "ssh", STOPPED, STARTING, True, id="ssh, start it began"),
        pytest.param("ssh", "ssh", STOPPED, RUNNING, False, id="ssh, running by then"),
        pytest.param("ssh", "ssh", RUNNING, RUNNING, False, id="ssh, was running"),
        pytest.param("start", "wait", STARTING, STARTING, True, id="start, while waiting"),
        pytest.param("start", "request", STARTING, STARTING, True, id="start, while requested"),
    ],
)
def test_ctrl_c_during_a_devbox_start_stops_only_a_start_this_command_began(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    fake_api: FakeApi,
    command: str,
    interrupted: str,
    before: dict[str, object],
    after: dict[str, object],
    stops: bool,
) -> None:
    def interrupt(*_: object) -> int:
        raise KeyboardInterrupt

    monkeypatch.setenv("HOME", str(tmp_path))
    monkeypatch.setattr("lazycloud.cli.devbox.run_ssh", interrupt)
    if interrupted == "wait":
        monkeypatch.setattr("lazycloud.cli.devbox.time.sleep", interrupt)
    fake_api.route("POST", f"{TEAM}/ssh/certificates")(
        lambda request: json_reply(
            {
                "certificate": "ssh-ed25519-cert-v01@openssh.com AAAA lazycloud",
                "principal": "root",
                "expires_at": NOW,
            },
            201,
        )
    )
    _serve_devbox(fake_api, before, after)
    if interrupted == "request":

        @fake_api.route("POST", f"{BOX_DEVBOX}/start")
        def start(request: ApiRequest) -> Reply:
            press_ctrl_c()
            return json_reply(STARTING)

    result = invoke_cli("devbox", "box", command)

    assert result.exit_code != 0
    assert len(fake_api.calls("POST", f"{BOX_DEVBOX}/stop")) == (1 if stops else 0)
