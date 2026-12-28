from __future__ import annotations

import shutil
import tempfile
from collections.abc import Callable, Iterator
from functools import partial
from pathlib import Path
from typing import Any

import pytest

HANDLERS = """
import asyncio

import lazycloud

app = lazycloud.App("demo")


@app.endpoint()
def shapes(kind: str):
    if kind == "pair":
        return ("a", "b")
    raise SystemExit(3)


@app.endpoint()
async def later(value: int) -> dict:
    await asyncio.sleep(0)
    return {"value": value}


async def lifespan(scope, receive, send):
    while scope["type"] == "lifespan":
        message = await receive()
        await send({"type": message["type"] + ".complete"})


service = app.asgi(name="service")(lifespan)


@app.realtime(name="talk")
def talk(message: str):
    return message


def stopping(ctx):
    print(f"stopping {ctx.handler}")


async def crashing_app(scope, receive, send):
    if scope["type"] != "http":
        raise RuntimeError("no lifespan")
    if scope["path"] == "/raise":
        raise RuntimeError("exploded")
    if scope["path"] == "/exit":
        raise SystemExit(3)


async def failing_app(scope, receive, send):
    message = await receive()
    if message["type"] == "lifespan.startup":
        await send({"type": "lifespan.startup.failed", "message": "no database"})
"""


@pytest.fixture
def workdir() -> Iterator[Path]:
    # Unix socket paths are limited to 107 bytes, and tmp_path can be longer.
    short = Path(tempfile.mkdtemp(prefix="lcrun-", dir="/tmp"))
    (short / "handlers.py").write_text(HANDLERS, encoding="utf-8")
    yield short
    shutil.rmtree(short)


@pytest.fixture
def serve(workdir: Path, start_http_runner: Callable[..., Any]) -> Any:
    return partial(start_http_runner, workdir)


def test_an_endpoint_may_be_async_return_a_tuple_and_survives_an_exit(serve: Any) -> None:
    runner = serve("handlers:later", "endpoint")
    runner.reply()
    assert runner.client.post("/", json={"value": 7}).json() == {"value": 7}

    runner = serve("handlers:shapes", "endpoint")
    runner.reply()
    assert runner.client.post("/", json={"kind": "exit"}).status_code == 500
    assert runner.client.post("/", json={"kind": "pair"}).json() == ["a", "b"]


def test_an_app_that_fails_its_startup_never_serves_and_one_that_crashes_goes_on(
    serve: Any,
) -> None:
    assert serve("handlers:failing_app", "web").reply()["type"] == "load_failed"

    runner = serve("handlers:crashing_app", "web")
    assert runner.reply() == {"type": "loaded"}
    for path in ("/raise", "/exit", "/silent"):
        assert runner.client.get(path).status_code == 500, path


@pytest.mark.parametrize(("handler", "kind"), [("service", "web"), ("talk", "realtime")])
def test_the_stop_hook_runs_when_the_server_is_told_to_exit(
    serve: Any, handler: str, kind: str
) -> None:
    runner = serve(f"handlers:{handler}", kind, hooks={"on_stop": ["handlers:stopping"]})
    assert runner.reply() == {"type": "loaded"}

    code, stdout, _ = runner.close()

    assert (code, stdout) == (0, f"stopping handlers:{handler}\n")
