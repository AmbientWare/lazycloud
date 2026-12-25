from __future__ import annotations

import json
import sys
from collections.abc import Callable
from pathlib import Path
from typing import Any

import pytest

HANDLERS = """
import asyncio
import dataclasses
import sys

from pydantic import BaseModel, SecretStr
from lazycloud._shared.task_context import current_root_task_id, current_task_id


class Point(BaseModel):
    x: int
    y: int


@dataclasses.dataclass
class Total:
    value: int
    point: Point


class Boom(Exception):
    pass


def add(point: Point, scale: int) -> Total:
    print("adding on stdout")
    print("adding on stderr", file=sys.stderr)
    return Total(value=(point.x + point.y) * scale, point=point)


def echo(value):
    return value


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

SDK_HANDLERS = """
import lazycloud

app = lazycloud.App("demo")


@app.function()
def whoami(count: int) -> dict:
    return {"task": lazycloud.current_task_id(), "count": count}
"""

# The conftest client; importlib mode keeps conftest out of the import path.
StartRunner = Callable[[Path], Any]


@pytest.fixture
def workdir(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> Path:
    (tmp_path / "handlers.py").write_text(HANDLERS, encoding="utf-8")
    (tmp_path / "sdk_handlers.py").write_text(SDK_HANDLERS, encoding="utf-8")
    (tmp_path / "broken.py").write_text("def handler(:\n", encoding="utf-8")
    (tmp_path / "exits.py").write_text("raise SystemExit(3)\n", encoding="utf-8")
    monkeypatch.setattr(sys, "path", [str(tmp_path), *sys.path])
    return tmp_path


def _json(args: list[object], kwargs: dict[str, object] | None = None) -> bytes:
    return json.dumps({"args": args, "kwargs": kwargs or {}}).encode()


def test_json_invocation_coerces_arguments_and_keeps_output_off_the_socket(
    workdir: Path, start_runner: StartRunner
) -> None:
    runner = start_runner(workdir)
    assert runner.load("handlers:add") == {"type": "loaded"}

    header, payload = runner.invoke(_json([{"x": 1, "y": 2}], {"scale": "3"}))

    assert header == {
        "type": "succeeded",
        "attempt_id": "task-1-attempt",
    }
    assert json.loads(payload) == {"value": 9, "point": {"x": 1, "y": 2}}
    code, stdout, stderr = runner.close()
    assert (code, stdout, stderr) == (0, "adding on stdout\n", "adding on stderr\n")
    assert start_runner(workdir).close() == (0, "", "")


def test_failures_report_the_error_and_keep_serving(
    workdir: Path, start_runner: StartRunner
) -> None:
    runner = start_runner(workdir)
    runner.load("handlers:fail")

    header, payload = runner.invoke(_json([]))
    assert header["type"] == "failed"
    assert header["attempt_id"] == "task-1-attempt"
    assert header["error"]["type"] == "handlers.Boom"
    assert header["error"]["message"] == "exploded"
    assert 'raise Boom("exploded")' in header["error"]["traceback"]
    assert payload == b""

    header, _ = runner.invoke(_json(["unexpected"]))
    assert header["error"]["type"] == "lazycloud._shared.errors.InvalidInputError"

    header, _ = runner.invoke(b"not json")
    assert header["error"]["type"] == "lazycloud._shared.errors.InvalidInputError"

    assert runner.close()[0] == 0

    for handler in ("make_image", "make_secret"):
        unencodable = start_runner(workdir)
        unencodable.load(f"handlers:{handler}")
        header, payload = unencodable.invoke(_json([]))
        assert header["type"] == "failed"
        assert header["error"]["type"] == "ValueError"


def test_a_handler_sees_its_task_and_root_task(workdir: Path, start_runner: StartRunner) -> None:
    runner = start_runner(workdir)
    runner.load("handlers:lineage")

    _, spawned = runner.invoke(_json([]), task_id="task-child", root_task_id="task-root")
    _, root = runner.invoke(_json([]), task_id="task-root")

    assert json.loads(spawned) == ["task-child", "task-root"]
    assert json.loads(root) == ["task-root", "task-root"]

    decorated = start_runner(workdir)
    assert decorated.load("sdk_handlers:whoami") == {"type": "loaded"}
    header, payload = decorated.invoke(_json(["4"]), task_id="task-sdk")
    assert header["type"] == "succeeded", header
    assert json.loads(payload) == {"task": "task-sdk", "count": 4}


@pytest.mark.parametrize(
    ("handler", "error_type"),
    [
        ("missing_module:handler", "ModuleNotFoundError"),
        ("broken:handler", "SyntaxError"),
        ("exits:handler", "SystemExit"),
        ("handlers:missing", "AttributeError"),
        ("handlers:NOT_CALLABLE", "TypeError"),
        ("handlers", "ValueError"),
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


@pytest.mark.parametrize(
    "frame",
    [
        (1 << 20) + 1,
        b'{"type": "invoke", "task_id": "t", "root_task_id": "t", "attempt_id": "a",}',
        b'{"type": "shutdown"}',
    ],
    ids=["oversized-header", "invoke-before-load", "unknown-type"],
)
def test_protocol_violations_exit_non_zero(
    workdir: Path, start_runner: StartRunner, frame: int | bytes
) -> None:
    runner = start_runner(workdir)
    if isinstance(frame, int):
        runner.sock.sendall(frame.to_bytes(4, "big"))
    else:
        runner.send_raw(frame)

    code, stdout, stderr = runner.close()

    assert code == 2
    assert stdout == ""
    assert stderr
