from __future__ import annotations

import json
import sys
from collections.abc import Callable
from pathlib import Path
from typing import Any

import pytest

HANDLERS = """
import asyncio

from pydantic import BaseModel, SecretStr
from lazycloud._shared.task_context import current_root_task_id, current_task_id


class Boom(Exception):
    pass


class Picture(BaseModel):
    png: bytes


def make_image():
    return Picture(png=bytes([0x89, 0xFF]))


def make_secret():
    return {"token": SecretStr("hunter2")}


def fail():
    raise Boom("exploded")


async def lineage():
    await asyncio.sleep(0)
    return [current_task_id(), current_root_task_id()]


NOT_CALLABLE = 3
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


def test_a_failure_names_its_exception_and_the_line_that_raised_it(
    workdir: Path, start_runner: StartRunner
) -> None:
    runner = start_runner(workdir)
    runner.load("handlers:fail")

    header, payload = runner.invoke(_json([]))
    assert header["type"] == "failed"
    assert header["error"]["type"] == "handlers.Boom"
    assert 'raise Boom("exploded")' in header["error"]["traceback"]
    assert payload == b""

    header, _ = runner.invoke(b"not json")
    assert header["error"]["type"] == "lazycloud._shared.errors.InvalidInputError"

    assert runner.close()[0] == 0


@pytest.mark.parametrize("handler", ["make_image", "make_secret"])
def test_a_result_that_holds_bytes_or_a_secret_is_refused(
    workdir: Path, start_runner: StartRunner, handler: str
) -> None:
    runner = start_runner(workdir)
    runner.load(f"handlers:{handler}")

    header, payload = runner.invoke(_json([]))

    assert (header["type"], header["error"]["type"], payload) == ("failed", "ValueError", b"")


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
    [
        ("broken:handler", "SyntaxError"),
        ("exits:handler", "SystemExit"),
        ("handlers:NOT_CALLABLE", "TypeError"),
    ],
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
