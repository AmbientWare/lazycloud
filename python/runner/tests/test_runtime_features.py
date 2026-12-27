from __future__ import annotations

import json
import sys
from collections.abc import Callable
from datetime import UTC, datetime, timedelta
from pathlib import Path
from typing import Any

import pytest

HOOKED = """
import logging
import sys
import time
from datetime import UTC, datetime

# Configured at import, before any attempt runs.
log = logging.getLogger("hooked")
log.addHandler(logging.StreamHandler(sys.stderr))
log.setLevel(logging.INFO)

from lazycloud._shared.task_context import current_task_deadline


def record(ctx):
    print(ctx.hook.value, ctx.status.value, ctx.error_type or "no error")


def time_left(ctx=None):
    limit = ctx.deadline if ctx else current_task_deadline()
    print("deadline", limit and limit.isoformat())


def overrun():
    while datetime.now(UTC) < current_task_deadline():
        time.sleep(0.01)
    raise TimeoutError("noticed the deadline")


def fail():
    raise ValueError("nope")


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


def test_a_hook_is_told_the_status_and_error_type_of_its_attempt(
    workdir: Path, start_runner: StartRunner
) -> None:
    runner = start_runner(workdir)
    _load(runner, "hooked:fail", hooks={"on_finish": ["hooked:record"]})

    _invoke(runner, "first", [], attempt_number=1, max_attempts=2, retry_on_error=True)
    runner.receive()
    _invoke(runner, "last", [], attempt_number=2, max_attempts=2)
    runner.receive()

    assert runner.close()[1].splitlines() == [
        "on_finish retry ValueError",
        "on_finish failed ValueError",
    ]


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
    passed = datetime.now(UTC) + timedelta(milliseconds=50)
    _invoke(runner, "late", [], deadline=passed.isoformat())
    _, stdout, _ = runner.close()
    assert stdout.splitlines() == ["on_running running no error"]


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
