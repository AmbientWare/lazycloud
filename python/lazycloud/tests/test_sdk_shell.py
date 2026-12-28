from __future__ import annotations

import json
import threading
from collections.abc import Callable, Iterator
from contextlib import AbstractContextManager, contextmanager
from typing import Any
from uuid import UUID

import pytest
from lazycloud.abstractions.shell import shell_of_container, shell_of_release
from lazycloud.control import resolve_control_client_config, workloads_client
from lazycloud.exceptions import SdkError
from lazycloud.terminal_shell import (
    InteractiveShell,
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
from tests.records import container_record
from tests.terminal import ScriptedTerminal

CONTAINER = "0192f0a0-0000-7000-8000-0000000000c1"
RELEASE = "0192f0a0-0000-7000-8000-0000000000a1"
NOW = "2026-10-01T12:00:00Z"


def instance(state: str = "ready") -> dict[str, object]:
    return {
        "id": CONTAINER,
        "release_id": RELEASE,
        "app": "tools",
        "name": "web",
        "kind": "pod",
        "state": state,
        "keep_warm_seconds": 600,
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


def redirect_to(url: str) -> Callable[..., AbstractContextManager[ShellWebSocket]]:
    def connector(target: str, **kwargs: Any) -> AbstractContextManager[ShellWebSocket]:
        path = target.split("/", 3)[3]
        return _connect_websocket(f"{url}/{path}", **kwargs)

    return connector


def test_a_shell_waits_for_its_container_and_bridges_the_terminal(fake_api: FakeApi) -> None:
    connect_path = f"/v1/workspaces/team/containers/{CONTAINER}/connect"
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
        status = shell_of_release(
            workloads_client(resolve_control_client_config()),
            UUID(RELEASE),
            interactive=InteractiveShell(connector=redirect_to(url), terminal=terminal),
        )

    assert status == 3
    assert fake_api.calls("POST", "/v1/workspaces/team/instances")[0].json() == {
        "release_id": RELEASE,
        "shell": True,
    }
    assert paths == [
        f"/v1/workspaces/team/containers/{CONTAINER}/shell?cols=100&rows=30&term=xterm"
    ]
    assert received == [{"type": "resize", "cols": 100, "rows": 30}, b"echo hi\r"]
    assert bytes(terminal.written) == b"$ hi\r\n"

    def refuse(connection: ServerConnection) -> None:
        connection.send(json.dumps({"type": "error", "message": "no shell in this image"}))

    with (
        shell_server(refuse) as (url, _),
        pytest.raises(SdkError, match="no shell in this image"),
    ):
        shell_of_container(
            workloads_client(resolve_control_client_config()),
            UUID(CONTAINER),
            interactive=InteractiveShell(
                connector=redirect_to(url), terminal=ScriptedTerminal([b"echo hi\r"])
            ),
        )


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
        lambda request: json_reply(container_record(CONTAINER, RELEASE))
    )

    with pytest.raises(KeyboardInterrupt):
        shell_of_release(workloads_client(resolve_control_client_config()), UUID(RELEASE))

    assert len(fake_api.calls("POST", f"{team}/containers/{CONTAINER}/stop")) == 1
