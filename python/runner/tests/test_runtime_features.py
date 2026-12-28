from __future__ import annotations

import json
import sys
from collections.abc import Callable
from pathlib import Path
from typing import Any

import pytest

HOOKED = """
import logging
import sys

# Configured at import, before any attempt runs.
log = logging.getLogger("hooked")
log.addHandler(logging.StreamHandler(sys.stderr))
log.setLevel(logging.INFO)

from lazycloud import App
from lazycloud._shared.errors import InvalidInputError
from lazycloud._shared.task_context import current_task_deadline
from lazycloud.schema import File, Schema


def record(ctx):
    print(ctx.task_id, "failed" if ctx.error else "running")


def time_left(ctx=None):
    limit = current_task_deadline()
    print("deadline", limit and limit.isoformat())


def overrun():
    raise TimeoutError("noticed the deadline")


def told(ctx):
    print("retrying" if ctx.retrying else "ended")


def counted(count: int):
    raise InvalidInputError("a call this handler made was refused")


@App("hooked").function(inputs=Schema({"file": File()}))
def opened(file):
    pass


def loud():
    log.info("logged")
    sys.stdout.buffer.write(b"raw bytes\\n")
"""

StartRunner = Callable[[Path], Any]

ALL_HOOKS = {
    name: ["hooked:record"]
    for name in ("on_running", "on_success", "on_error", "on_retry", "on_failure", "on_finish")
}


@pytest.fixture
def workdir(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> Path:
    (tmp_path / "hooked.py").write_text(HOOKED, encoding="utf-8")
    monkeypatch.setattr(sys, "path", [str(tmp_path), *sys.path])
    return tmp_path


def _load(runner: Any, handler: str, **extra: Any) -> dict[str, Any]:
    runner.send({"type": "load", "protocol_version": 1, "handler": handler, **extra})
    header, _ = runner.receive()
    return header


def _invoke(runner: Any, attempt: str, args: list[object], **extra: Any) -> None:
    runner.send(
        {
            "type": "invoke",
            "task_id": f"task-{attempt}",
            "attempt_id": attempt,
            **extra,
        },
        json.dumps({"args": args, "kwargs": {}}).encode(),
    )


def test_a_handler_and_its_hooks_see_the_deadline_and_no_hook_follows_it(
    workdir: Path, start_runner: StartRunner
) -> None:
    runner = start_runner(workdir)
    _load(runner, "hooked:time_left", hooks={"on_running": ["hooked:time_left"]})
    _invoke(runner, "limited", [], deadline="2100-01-02T03:04:05Z")
    assert runner.receive()[0]["type"] == "succeeded"
    _invoke(runner, "unlimited", [])
    assert runner.receive()[0]["type"] == "succeeded"
    assert runner.close()[1].splitlines() == [
        *["deadline 2100-01-02T03:04:05+00:00"] * 2,
        *["deadline None"] * 2,
    ]

    runner = start_runner(workdir)
    _load(runner, "hooked:overrun", hooks=ALL_HOOKS)
    _invoke(runner, "late", [], deadline="2000-01-02T03:04:05Z")
    assert runner.close()[1].splitlines() == ["task-late running"]


def test_a_logger_set_up_at_import_and_raw_bytes_reach_their_attempts_output(
    workdir: Path, start_runner: StartRunner
) -> None:
    runner = start_runner(workdir)
    assert _load(runner, "hooked:loud", concurrency=2) == {"type": "loaded"}

    _invoke(runner, "a", [])
    output: dict[str, bytes] = {}
    for _ in range(2):
        header, payload = runner.receive()
        output[header["stream"]] = payload

    assert output == {"stdout": b"raw bytes\n", "stderr": b"logged\n"}
    assert runner.receive()[0]["type"] == "succeeded"


@pytest.mark.parametrize(
    ("handler", "args", "final"),
    [
        ("counted", ["many"], True),
        ("counted", [], True),
        ("opened", [3], True),
        ("opened", ["http://127.0.0.1:1/report.csv"], False),
        ("counted", [3], False),
    ],
)
def test_only_arguments_the_handler_can_never_take_end_the_task_at_once(
    workdir: Path, start_runner: StartRunner, handler: str, args: list[object], final: bool
) -> None:
    runner = start_runner(workdir)
    _load(runner, f"hooked:{handler}", hooks={"on_error": ["hooked:told"]})

    _invoke(runner, "a", args, retry_on_error=True)

    header, _ = runner.receive()
    assert (header["type"], header["final"]) == ("failed", final)
    assert runner.close()[1].split() == ["ended" if final else "retrying"]
