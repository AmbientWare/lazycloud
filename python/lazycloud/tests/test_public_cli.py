from __future__ import annotations

import json
from pathlib import Path

import pytest
from lazycloud.cli.main import start as client_start

from tests.api_server import FakeApi


@pytest.mark.usefixtures("isolated_imports")
def test_json_mode_prints_only_the_result_and_exits_2_for_usage_and_1_for_other_failures(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    (tmp_path / "json_results.py").write_text(
        "import numpy as np\n"
        "class Result:\n"
        "    def __repr__(self): return 'PythonResult()'\n"
        "def array(): return np.array([1, 2, 3])\n"
        "def plain(): return {'value': [1, None, 3]}\n"
        "def python(): return {'array': np.array([1, 2, 3]), 'object': Result()}\n",
        encoding="utf-8",
    )
    monkeypatch.chdir(tmp_path)

    def run(*args: str) -> tuple[object, str, str]:
        try:
            client_start(args=list(args), prog_name="lazycloud")
            code: object = 0
        except SystemExit as exited:
            code = exited.code
        captured = capsys.readouterr()
        return code, captured.out, captured.err

    code, out, _ = run("--json", "run", "json_results:plain")
    assert code == 0
    assert json.loads(out) == {"value": [1, None, 3]}

    code, out, _ = run("run", "json_results:python")
    assert code == 0
    assert "array([1, 2, 3])" in out and "PythonResult()" in out

    code, out, err = run("--json", "run", "json_results:array")
    assert (code, out) == (1, "")
    assert json.loads(err)["error"]["type"] == "result_not_json_serializable"

    code, out, err = run("--json", "does-not-exist")
    assert (code, out) == (2, "")
    assert json.loads(err)["error"]["type"] == "invalid_usage"


@pytest.mark.parametrize(
    "command",
    [
        ("volume", "delete", "vol-a"),
        ("secret", "delete", "API_TOKEN"),
        ("cloud", "forget"),
        ("database", "delete", "orders"),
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
