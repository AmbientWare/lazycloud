from __future__ import annotations

import json
import sys
from collections.abc import Callable
from pathlib import Path
from typing import Any

import pytest

HANDLERS = """
import asyncio

from lazycloud._shared.task_context import current_root_task_id, current_task_id


async def lineage():
    await asyncio.sleep(0)
    return [current_task_id(), current_root_task_id()]
"""

# The conftest client; importlib mode keeps conftest out of the import path.
StartRunner = Callable[[Path], Any]


@pytest.fixture
def workdir(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> Path:
    (tmp_path / "handlers.py").write_text(HANDLERS, encoding="utf-8")
    (tmp_path / "broken.py").write_text("def handler(:\n", encoding="utf-8")
    (tmp_path / "exits.py").write_text("raise SystemExit(3)\n", encoding="utf-8")
    monkeypatch.setattr(sys, "path", [str(tmp_path), *sys.path])
    return tmp_path


def _json(args: list[object]) -> bytes:
    return json.dumps({"args": args, "kwargs": {}}).encode()


def test_an_async_handler_sees_its_task_and_root_task(
    workdir: Path, start_runner: StartRunner
) -> None:
    runner = start_runner(workdir)
    runner.load("handlers:lineage")

    _, spawned = runner.invoke(_json([]), task_id="task-child", root_task_id="task-root")
    _, root = runner.invoke(_json([]), task_id="task-root")

    assert json.loads(spawned) == ["task-child", "task-root"]
    assert json.loads(root) == ["task-root", "task-root"]


@pytest.mark.parametrize(
    ("handler", "error_type"),
    [("broken:handler", "SyntaxError"), ("exits:handler", "SystemExit")],
)
def test_load_failure_is_reported_before_exit(
    workdir: Path, start_runner: StartRunner, handler: str, error_type: str
) -> None:
    runner = start_runner(workdir)

    header = runner.load(handler)

    assert header["type"] == "load_failed"
    assert header["error"]["type"] == error_type
    assert header["error"]["traceback"]
    assert runner.process.wait(timeout=30) == 1
