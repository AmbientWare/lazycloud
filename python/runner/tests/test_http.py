from __future__ import annotations

import shutil
import tempfile
from collections.abc import Callable, Iterator
from functools import partial
from pathlib import Path
from typing import Any

import pytest
from websockets.exceptions import ConnectionClosed
from websockets.sync.client import unix_connect

HANDLERS = """
import asyncio

import lazycloud
from lazycloud._shared.errors import InvalidInputError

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


def signed(factor: int):
    request = lazycloud.current_request()
    return [
        request.method,
        request.path,
        request.query,
        request.headers["X-Signature"],
        len(request.body),
        factor,
    ]


async def signed_later(factor: int):
    await asyncio.sleep(0)
    return signed(factor)


threaded = app.endpoint(name="threaded")(signed)
awaited = app.endpoint(name="awaited")(signed_later)


@app.endpoint()
def calling():
    raise InvalidInputError("the other function takes no such argument")


async def lifespan(scope, receive, send):
    while scope["type"] == "lifespan":
        message = await receive()
        await send({"type": message["type"] + ".complete"})


service = app.web(name="service")(lifespan)


@app.realtime(name="talk")
def talk(message: str):
    return message


@app.realtime(name="halve")
def halve(number: int):
    if number % 2:
        raise InvalidInputError("the secret is 42")
    return number // 2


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


@pytest.mark.parametrize("handler", ["threaded", "awaited"])
def test_an_endpoint_reads_the_request_it_answers(serve: Any, handler: str) -> None:
    runner = serve(f"handlers:{handler}", "endpoint")
    runner.reply()

    answer = runner.client.put(
        "/orders?factor=3",
        content=b' {"factor": 2}',
        headers=[("x-signature", "one"), ("x-signature", "two")],
    )

    assert answer.json() == ["PUT", "/orders", {"factor": ["3"]}, ["one", "two"], 14, 3]


def test_only_a_request_whose_own_arguments_are_refused_answers_400(serve: Any) -> None:
    runner = serve("handlers:calling", "endpoint")
    runner.reply()

    assert runner.client.post("/", json={"unknown": 1}).status_code == 400
    assert runner.client.post("/").status_code == 500


@pytest.mark.parametrize(
    ("message", "code", "reason"),
    [
        ('"six"', 1007, "valid integer"),
        ("six", 1007, "not JSON"),
        ("7", 1011, "the handler failed"),
    ],
)
def test_a_realtime_client_is_told_what_is_wrong_with_its_message_and_nothing_of_the_handler(
    serve: Any, message: str, code: int, reason: str
) -> None:
    runner = serve("handlers:halve", "realtime")
    runner.reply()

    with unix_connect(runner.path, "ws://realtime/") as connection:
        connection.send("6")
        assert connection.recv() == "3"
        connection.send(message)
        with pytest.raises(ConnectionClosed) as closed:
            connection.recv()

    assert closed.value.rcvd is not None
    assert closed.value.rcvd.code == code
    assert reason in closed.value.rcvd.reason
    assert "secret" not in closed.value.rcvd.reason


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
