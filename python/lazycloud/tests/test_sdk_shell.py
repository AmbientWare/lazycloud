from __future__ import annotations

import json
import threading
from collections.abc import Callable, Iterator
from contextlib import AbstractContextManager, contextmanager
from typing import Any

import pytest
from lazycloud.abstractions.shell import Shell, ShellSession
from lazycloud.terminal_shell import (
    InteractiveShell,
    ShellConnectionError,
    ShellWebSocket,
    _connect_websocket,
)
from websockets.sync.server import ServerConnection, serve

from tests.api_server import (
    TOKEN,
    ApiRequest,
    FakeApi,
    Reply,
    error_reply,
    json_reply,
    press_ctrl_c,
)
from tests.terminal import ScriptedTerminal

CONTAINER = "0192f0a0-0000-7000-8000-0000000000c1"
RELEASE = "0192f0a0-0000-7000-8000-0000000000a1"
NOW = "2026-10-01T12:00:00Z"


STOPPED: dict[str, object] = {
    "id": CONTAINER,
    "release_id": RELEASE,
    "app": "tools",
    "function": "web",
    "kind": "pod",
    "state": "stopped",
    "slots": 1,
    "running_tasks": 0,
    "cpu_millis": 1000,
    "memory_mib": 128,
    "created_at": NOW,
}


def instance(state: str = "ready") -> dict[str, object]:
    return {
        "id": CONTAINER,
        "release_id": RELEASE,
        "app": "tools",
        "name": "web",
        "kind": "pod",
        "state": state,
        "created_at": NOW,
    }


@contextmanager
def shell_server(handler: Callable[[ServerConnection], None]) -> Iterator[tuple[str, list[str]]]:
    paths: list[str] = []

    def accept(connection: ServerConnection) -> None:
        assert connection.request is not None
        assert connection.request.headers["Authorization"] == f"Bearer {TOKEN}"
        paths.append(connection.request.path)
        handler(connection)

    with serve(accept, "127.0.0.1", 0) as server:
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            yield f"ws://127.0.0.1:{server.socket.getsockname()[1]}", paths
        finally:
            server.shutdown()
            thread.join()


def redirect_to(
    url: str, opened: list[str]
) -> Callable[..., AbstractContextManager[ShellWebSocket]]:
    def connector(target: str, **kwargs: Any) -> AbstractContextManager[ShellWebSocket]:
        opened.append(target)
        path = target.split("/", 3)[3]
        return _connect_websocket(f"{url}/{path}", **kwargs)

    return connector


def test_a_shell_waits_for_its_container_bridges_the_terminal_and_stops_the_one_it_started(
    fake_api: FakeApi,
) -> None:
    connect_path = f"/v1/workspaces/team/containers/{CONTAINER}/connect"
    stop_path = f"/v1/workspaces/team/containers/{CONTAINER}/stop"
    fake_api.route("POST", stop_path)(lambda request: json_reply(STOPPED))
    fake_api.route("POST", "/v1/workspaces/team/instances")(
        lambda request: json_reply(instance("pending"), 201)
    )
    starting = [error_reply("unavailable", "container is starting", 503)]
    fake_api.route("POST", connect_path)(
        lambda request: starting.pop() if starting else json_reply(instance())
    )
    received: list[object] = []

    def handler(connection: ServerConnection) -> None:
        connection.send(b"$ ")
        received.append(json.loads(connection.recv()))
        received.append(connection.recv())
        connection.send(b"hi\r\n")
        connection.send(json.dumps({"type": "exit", "code": 3}))

    terminal = ScriptedTerminal([b"echo hi\r"])
    with shell_server(handler) as (url, paths):
        shell = Shell(
            interactive_shell=InteractiveShell(connector=redirect_to(url, []), terminal=terminal),
            ready_retry_seconds=0,
        )
        status = shell.connect(shell.create_standalone(RELEASE))

    assert status == 3
    assert fake_api.calls("POST", "/v1/workspaces/team/instances")[0].json() == {
        "release_id": RELEASE,
        "shell": True,
    }
    assert len(fake_api.calls("POST", stop_path)) == 1
    assert paths == [
        f"/v1/workspaces/team/containers/{CONTAINER}/shell?cols=100&rows=30&term=xterm"
    ]
    assert received == [{"type": "resize", "cols": 100, "rows": 30}, b"echo hi\r"]
    assert bytes(terminal.written) == b"$ hi\r\n"

    def refuse(connection: ServerConnection) -> None:
        connection.send(json.dumps({"type": "error", "message": "no shell in this image"}))

    session = ShellSession(container_id=CONTAINER, stub_id=RELEASE)
    with shell_server(refuse) as (url, _):
        refused = Shell(
            interactive_shell=InteractiveShell(
                connector=redirect_to(url, []), terminal=ScriptedTerminal([b"echo hi\r"])
            )
        )
        with pytest.raises(ShellConnectionError, match="no shell in this image"):
            refused.connect(session)
    assert len(fake_api.calls("POST", stop_path)) == 1, "a shell stops only a container it started"

    fake_api.route("POST", connect_path)(
        lambda request: error_reply("conflict", "the container stopped: crashed", 409)
    )
    with pytest.raises(ShellConnectionError):
        Shell().connect(session)


@pytest.mark.parametrize("pressed", ["create", "wait"])
def test_ctrl_c_before_a_standalone_shell_attaches_stops_its_container(
    fake_api: FakeApi, pressed: str
) -> None:
    team = "/v1/workspaces/team"

    @fake_api.route("POST", f"{team}/instances")
    def create(request: ApiRequest) -> Reply:
        if pressed == "create":
            press_ctrl_c()
        return json_reply(instance("pending"), 201)

    @fake_api.route("POST", f"{team}/containers/{CONTAINER}/connect")
    def connect(request: ApiRequest) -> Reply:
        press_ctrl_c()
        return error_reply("unavailable", "container is starting", 503)

    fake_api.route("POST", f"{team}/containers/{CONTAINER}/stop")(
        lambda request: json_reply(STOPPED)
    )
    shell = Shell()

    with pytest.raises(KeyboardInterrupt):
        shell.connect(shell.create_standalone(RELEASE))

    assert len(fake_api.calls("POST", f"{team}/containers/{CONTAINER}/stop")) == 1
