from __future__ import annotations

import json
import os
import subprocess
import sys
from pathlib import Path

import pytest
from lazycloud.cli.main import start as client_start
from lazycloud.self_update import pin_command

from tests.api_server import TEAM, FakeApi, json_reply
from tests.project import write_files
from tests.records import app_record, record_id, workload_record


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


@pytest.mark.parametrize(
    ("typed", "offered"),
    [
        (("app", "pause", ""), ["billing", "reports"]),
        (("workload", "stop", "ni"), ["nightly"]),
        (("workload", "stop", "ni", "--app", "bi"), ["billing"]),
        (("run", "tools", ":", "h"), ["hello"]),
    ],
    ids=["app", "workload", "app option", "reference"],
)
def test_tab_in_bash_offers_the_names_that_fit(
    tmp_path: Path, fake_api: FakeApi, typed: tuple[str, ...], offered: list[str]
) -> None:
    apps = [app_record(record_id(n), name=name) for n, name in enumerate(["billing", "reports"], 1)]
    workloads = [
        workload_record(record_id(n), name) for n, name in enumerate(["nightly", "weekly"], 1)
    ]
    fake_api.route("GET", f"{TEAM}/apps")(lambda _: json_reply({"apps": apps}))
    fake_api.route("GET", f"{TEAM}/workloads")(lambda _: json_reply({"workloads": workloads}))
    tools = 'import lazycloud\napp = lazycloud.App("tools")\n@app.function()\ndef hello(): ...\n'
    write_files(tmp_path, {"tools.py": tools})
    words = ("lazycloud", *typed)

    completed = subprocess.run(
        [Path(sys.executable).parent / "lazycloud"],
        cwd=tmp_path,
        env={
            **os.environ,
            "_LAZYCLOUD_COMPLETE": "complete_bash",
            "COMP_WORDS": "\n".join(words),
            "COMP_CWORD": str(len(words) - 1),
        },
        capture_output=True,
        encoding="utf-8",
        check=False,
    )

    assert (completed.stdout.split(), completed.stderr) == (offered, "")


@pytest.mark.parametrize(
    ("declared", "command"),
    [
        ('[dependency-groups]\ndev = ["lazycloud-client==0.2.42"]', "uv add --group dev"),
        ('[project]\ndependencies = ["lazycloud_client==0.2.42"]', "uv add"),
        ('[dependency-groups]\ndev = ["lazycloud-client>=0.2"]', None),
    ],
)
def test_the_update_notice_changes_a_pin_that_holds_the_project_back(
    tmp_path: Path, declared: str, command: str | None
) -> None:
    write_files(tmp_path, {"pyproject.toml": declared})

    expected = command and f"{command} lazycloud-client==0.2.43"
    assert pin_command(tmp_path, "0.2.43") == expected
