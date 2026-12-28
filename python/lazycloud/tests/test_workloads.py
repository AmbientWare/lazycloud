from __future__ import annotations

import asyncio
import json
import threading
from collections.abc import Callable, Coroutine, Iterator
from pathlib import Path
from typing import Any

import pytest
from lazycloud.clients.api import ApiClient
from lazycloud.clients.workloads import WorkloadsClient
from lazycloud.exceptions import SandboxConnectionError, SdkError

from lazycloud import SandboxInstance, lookup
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
from tests.records import (
    NOW,
    RELEASE_ID,
    container_record,
    process_record,
    record_id,
    task_record,
)

pytestmark = pytest.mark.usefixtures("isolated_imports")

CONTAINER = "0192f0a0-0000-7000-8000-0000000000c1"
WORKLOAD = "0192f0a0-0000-7000-8000-0000000000d1"
HOST_KEY = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl"
BOX = f"{TEAM}/containers/{CONTAINER}"
WEB = f"{TEAM}/apps/tools/workloads/pod/web"

TOOLS = """\
import lazycloud

app = lazycloud.App("tools")
scratch = app.sandbox("scratch")
"""


def _instance(state: str = "pending", **extra: object) -> dict[str, object]:
    return {
        "id": CONTAINER,
        "release_id": RELEASE_ID,
        "app": "tools",
        "name": "scratch",
        "kind": "sandbox",
        "state": state,
        "keep_warm_seconds": 600,
        "created_at": NOW,
        **extra,
    }


@pytest.mark.parametrize("ending", ["ctrl-c at create", "start fails", "ctrl-c while stopping"])
def test_a_sandbox_the_client_started_and_could_not_hand_over_is_stopped(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi, ending: str
) -> None:
    tools = import_project(tmp_path, monkeypatch, "tools", TOOLS)

    @fake_api.route("POST", f"{TEAM}/instances")
    def create(request: ApiRequest) -> Reply:
        if ending == "ctrl-c at create":
            press_ctrl_c()
        return json_reply(_instance(), 201)

    fake_api.route("POST", f"{BOX}/connect")(
        lambda request: error_reply("conflict", "the container is stopped", 409)
    )
    fake_api.route("GET", BOX)(
        lambda _: json_reply(
            container_record(CONTAINER, RELEASE_ID, "stopped", exit_message="the disk is full")
        )
    )

    @fake_api.route("POST", f"{BOX}/stop")
    def stop(request: ApiRequest) -> Reply:
        if ending == "ctrl-c while stopping":
            press_ctrl_c()
        return json_reply(container_record(CONTAINER, RELEASE_ID))

    raised = SandboxConnectionError if ending == "start fails" else KeyboardInterrupt
    with pytest.raises(raised, match="the disk is full" if ending == "start fails" else None):
        tools.scratch.create(release_id=RELEASE_ID)

    assert len(fake_api.calls("POST", f"{BOX}/stop")) == 1
    if ending == "ctrl-c at create":
        assert not fake_api.calls("POST", f"{BOX}/connect")


def test_a_cancelled_async_create_stops_the_sandbox_it_started(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi
) -> None:
    tools = import_project(tmp_path, monkeypatch, "tools", TOOLS)
    waiting, cancelled = threading.Event(), threading.Event()
    fake_api.route("POST", f"{TEAM}/instances")(lambda _: json_reply(_instance(), 201))

    @fake_api.route("POST", f"{BOX}/connect")
    def connect(request: ApiRequest) -> Reply:
        waiting.set()
        cancelled.wait()
        return error_reply("unavailable", "the container is starting", 503)

    fake_api.route("POST", f"{BOX}/stop")(
        lambda _: json_reply(container_record(CONTAINER, RELEASE_ID))
    )
    creating = tools.scratch.aio.create(release_id=RELEASE_ID)

    asyncio.run(_cancelled(creating, once=waiting, then=cancelled))

    assert len(fake_api.calls("POST", f"{BOX}/connect")) == 1
    assert len(fake_api.calls("POST", f"{BOX}/stop")) == 1


@pytest.mark.parametrize("moment", ["while it starts", "while it runs"])
def test_a_cancelled_async_run_kills_its_command(fake_api: FakeApi, moment: str) -> None:
    reached, cancelled, killed = threading.Event(), threading.Event(), threading.Event()

    def hold() -> None:
        reached.set()
        cancelled.wait()

    @fake_api.route("POST", f"{BOX}/processes")
    def start(request: ApiRequest) -> Reply:
        if moment == "while it starts":
            hold()
        return json_reply(process_record(running=True, exit_code=None))

    @fake_api.route("GET", f"{BOX}/processes/p")
    def read(request: ApiRequest) -> Reply:
        if moment == "while it runs":
            hold()
        ended = killed.is_set()
        return json_reply(process_record(running=not ended, exit_code=137 if ended else None))

    @fake_api.route("POST", f"{BOX}/processes/p/kill")
    def kill(request: ApiRequest) -> Reply:
        killed.set()
        return 204, {}, b""

    running = _sandbox(fake_api).aio.run(["sleep", "60"])

    asyncio.run(_cancelled(running, once=reached, then=cancelled))

    assert len(fake_api.calls("POST", f"{BOX}/processes/p/kill")) == 1


@pytest.mark.parametrize("work", ["attach", "remote"])
def test_a_cancelled_async_call_stops_reading_its_stream(fake_api: FakeApi, work: str) -> None:
    reading, left, task = threading.Event(), threading.Event(), record_id(6)
    held: list[bool] = []

    def silent(first: dict[str, object]) -> Reply:
        def lines() -> Iterator[bytes]:
            yield json.dumps(first).encode() + b"\n"
            reading.set()
            held.append(not left.wait(30))

        return 200, {"Content-Type": "application/x-ndjson"}, lines()

    entry: dict[str, object] = {"id": 1, "container_id": CONTAINER, "stream": "stdout"}
    entry |= {"data": "1\n", "time": NOW, "created_at": NOW}
    fake_api.route("GET", BOX)(lambda _: json_reply(container_record(CONTAINER, RELEASE_ID)))
    fake_api.route("GET", f"{BOX}/output")(lambda _: silent(entry))
    fake_api.route("POST", f"{TEAM}/apps/reports/workloads/function/total/run")(
        lambda _: silent({"task": task_record(task)})
    )
    fake_api.route("GET", f"{TEAM}/tasks/{task}")(lambda _: json_reply(task_record(task)))
    cancelling = fake_api.route("POST", f"{TEAM}/tasks/{task}/cancel")
    cancelling(lambda _: json_reply(task_record(task, "cancelled")))
    calls: dict[str, Callable[[], Coroutine[Any, Any, Any]]] = {
        "attach": _sandbox(fake_api).aio.attach,
        "remote": lookup("reports", "total").async_remote,
    }

    asyncio.run(_cancelled(calls[work](), once=reading, then=threading.Event()))
    left.set()

    assert not any(held)
    cancelled = fake_api.calls("POST", f"{TEAM}/tasks/{task}/cancel")
    assert len(cancelled) == (1 if work == "remote" else 0)


async def _cancelled(
    work: Coroutine[Any, Any, object], *, once: threading.Event, then: threading.Event
) -> None:
    task = asyncio.create_task(work)
    while not once.is_set() and not task.done():
        await asyncio.sleep(0.01)
    task.cancel()
    await asyncio.sleep(0)
    then.set()
    with pytest.raises(asyncio.CancelledError):
        await task


def _sandbox(fake_api: FakeApi) -> SandboxInstance:
    client = WorkloadsClient(ApiClient(endpoint=fake_api.url, token=TOKEN), "team")
    return SandboxInstance(CONTAINER, release_id=RELEASE_ID, _connected=client)


def test_a_listing_the_server_cut_short_is_an_error_and_not_a_partial_result(
    fake_api: FakeApi,
) -> None:
    fake_api.route("GET", f"{BOX}/files")(lambda _: json_reply({"files": [], "truncated": True}))

    with pytest.raises(SdkError, match="more entries"):
        _sandbox(fake_api).files.list("big")


DEVBOX = f"{TEAM}/apps/tools/workloads/pod/box/devbox"


def _devbox(state: str) -> dict[str, object]:
    return {
        "workload_id": WORKLOAD,
        "name": "box",
        "app": "tools",
        "ssh_command": "lazycloud ssh box",
        "ssh_host": "lazycloud-team-tools-box",
        "state": state,
        "phase": state,
        "open_connections": 0,
    }


@pytest.mark.parametrize(
    ("command", "states", "stops"),
    [
        pytest.param(["ssh", "box"], ["stopped", "starting"], True, id="ssh, start it began"),
        pytest.param(["ssh", "box"], ["running", "running"], False, id="ssh, was running"),
        pytest.param(["devbox", "start", "box"], ["starting"], True, id="start, while waiting"),
    ],
)
def test_ctrl_c_during_a_devbox_start_stops_only_a_start_this_command_began(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    fake_api: FakeApi,
    command: list[str],
    states: list[str],
    stops: bool,
) -> None:
    def interrupt(*_: object) -> int:
        raise KeyboardInterrupt

    monkeypatch.setenv("HOME", str(tmp_path))
    monkeypatch.setattr("lazycloud.cli.ssh.run_ssh", interrupt)
    if "start" in command:
        monkeypatch.setattr("lazycloud.cli.devbox.time.sleep", interrupt)
    host: dict[str, object] = {
        "app": "tools",
        "pod": "box",
        "role": "devbox",
        "workload_id": WORKLOAD,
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

    result = invoke_cli(*command)

    assert result.exit_code != 0
    assert len(fake_api.calls("POST", f"{DEVBOX}/stop")) == (1 if stops else 0)
