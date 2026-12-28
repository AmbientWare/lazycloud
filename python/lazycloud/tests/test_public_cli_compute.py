from __future__ import annotations

import json
import shlex
from pathlib import Path

import pytest
from lazycloud.cli.main import start

from tests.api_server import ApiRequest, FakeApi, Reply, json_reply
from tests.records import NOW, machine_record, record_id


def _serve_join(api: FakeApi, command: str) -> None:
    @api.route("POST", "/v1/machines/join-command")
    def join(request: ApiRequest) -> Reply:
        body = request.json()
        machine = machine_record(
            record_id(0), body["name"], workspaces=body["workspaces"], lifecycle="requested"
        )
        return json_reply({"command": command, "expires_at": NOW, "machine": machine}, 201)


def test_machine_join_runs_the_servers_command_with_the_given_limits_and_exits_with_its_code(
    fake_api: FakeApi, tmp_path: Path, capfd: pytest.CaptureFixture[str]
) -> None:
    recorded, outcome = tmp_path / "args", tmp_path / "outcome"
    _serve_join(
        fake_api,
        f'sh -c \'printf "%s\\n" "$@" > {shlex.quote(str(recorded))}; echo installing;'
        f' c=$(cat {shlex.quote(str(outcome))}); [ "$c" = int ] && kill -INT $$; exit "$c"\' join',
    )
    limits = [
        "--service-name",
        "lazycloud agent",
        "--state-dir",
        str(tmp_path / "state dir"),
        "--max-cpu",
        "4",
        "--max-memory",
        "16Gi",
        "--max-gpus",
        "1",
    ]

    def join(code: str, *extra: str) -> tuple[object, str]:
        outcome.write_text(code)
        try:
            start(["machine", "join", "gpu-1", "--workspace", "team", "--workspace", "dev", *extra])
            exit_code: object = 0
        except SystemExit as exited:
            exit_code = exited.code
        return exit_code, capfd.readouterr().out

    code, _ = join("0", "--gpu", "L4", *limits)
    assert code == 0
    assert fake_api.calls("POST", "/v1/machines/join-command")[0].json() == {
        "name": "gpu-1",
        "workspaces": ["team", "dev"],
        "gpu": ["L4"],
    }
    assert recorded.read_text().splitlines() == ["--background", *limits]

    devices = ["--gpu-id", "0", "--gpu-id", "1"]
    code, _ = join("0", "--foreground", *devices)
    assert code == 0
    assert recorded.read_text().splitlines() == ["--foreground", "--gpu-ids", "0,1"]

    background = ["--background", "--service-manager", "systemd"]
    code, out = join("0", "--json", *background, *devices)
    assert code == 0
    assert json.loads(out) == {"status": "running"}
    assert recorded.read_text().splitlines() == [*background, "--gpu-ids", "0,1"]

    for interrupted in ("130", "int"):
        code, _ = join(interrupted, *background)
        assert code == 0, interrupted
    code, _ = join("3", *background)
    assert code == 3
