from __future__ import annotations

import json

import pytest
from lazycloud.cli.main import start as client_start

from tests.api_server import FakeApi


@pytest.mark.parametrize(
    ("args", "code", "error"),
    [
        (("does-not-exist",), 2, "invalid_usage"),
        (("run", "no_such_file.py:handler"), 2, "invalid_handler"),
        (("secret", "list"), 1, "not_found"),
    ],
)
def test_json_mode_prints_only_an_error_and_exits_2_for_usage_and_1_for_other_failures(
    fake_api: FakeApi,
    capsys: pytest.CaptureFixture[str],
    args: tuple[str, ...],
    code: int,
    error: str,
) -> None:
    del fake_api

    with pytest.raises(SystemExit) as exited:
        client_start(args=["--json", *args], prog_name="lazycloud")

    captured = capsys.readouterr()
    assert (exited.value.code, captured.out) == (code, "")
    assert json.loads(captured.err)["error"]["type"] == error


@pytest.mark.parametrize(
    "command",
    [
        ("app", "delete", "reports"),
        ("workload", "delete", "web"),
        ("volume", "delete", "vol-a"),
        ("volume", "rm", "vol-a/data"),
        ("domain", "delete", "app.example.com"),
        ("webhook", "delete", "0192f0a0-0000-7000-8000-000000000005"),
        ("workspace", "delete", "review"),
        ("profile", "delete", "default"),
        ("secret", "delete", "API_TOKEN"),
        ("cloud", "disconnect"),
        ("cloud", "forget"),
        ("machine", "delete", "0192f0a0-0000-7000-8000-000000000002"),
        ("container", "snapshot", "delete", "0192f0a0-0000-7000-8000-000000000003"),
        ("image", "delete", "img_0123456789abcdef01234567"),
        ("disk", "delete", "scratch"),
        ("artifact", "delete", "0192f0a0-0000-7000-8000-000000000004"),
        ("database", "delete", "orders"),
        ("database", "credential", "delete", "orders", "reports"),
        ("database", "backup", "delete", "0192f0a0-0000-7000-8000-000000000001"),
    ],
)
def test_a_destructive_command_without_a_terminal_does_nothing_unless_given_yes(
    fake_api: FakeApi, capsys: pytest.CaptureFixture[str], command: tuple[str, ...]
) -> None:
    with pytest.raises(SystemExit) as raised:
        client_start(args=["--json", *command], prog_name="lazycloud")

    assert raised.value.code == 1
    captured = capsys.readouterr()
    assert captured.out == ""
    assert json.loads(captured.err)["error"]["type"] == "confirmation_required"
    assert fake_api.requests == []
