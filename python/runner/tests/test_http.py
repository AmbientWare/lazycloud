from __future__ import annotations

import json
import shutil
import tempfile
from collections.abc import Callable, Iterator
from functools import partial
from pathlib import Path
from typing import Any

import pytest
from websockets.sync.client import unix_connect

HANDLERS = """
import asyncio
import dataclasses

import lazycloud
from pydantic import BaseModel

app = lazycloud.App("demo")


class WordCount(BaseModel):
    words: int


@app.endpoint(name="count", route="/word-count", methods=["POST"])
def count(text: str, scale: float = 1.0) -> WordCount:
    return WordCount(words=int(len(text.split()) * scale))


@app.endpoint()
def shapes(kind: str):
    if kind == "text":
        return "hello"
    if kind == "bytes":
        return b"\\x00\\x01"
    if kind == "created":
        return {"made": True}, 201, {"X-Made": "yes"}
    if kind == "pair":
        return ("a", "b")
    if kind == "informational":
        return "early", 103
    if kind == "boom":
        raise RuntimeError("exploded")
    return None


@app.endpoint()
async def later(value: int) -> dict:
    await asyncio.sleep(0)
    return {"value": value}


async def stream(scope, receive, send):
    if scope["type"] == "lifespan":
        while True:
            message = await receive()
            await send({"type": message["type"] + ".complete"})
            if message["type"] == "lifespan.shutdown":
                return
    if scope["type"] == "websocket":
        await receive()
        await send({"type": "websocket.accept"})
        while True:
            message = await receive()
            if message["type"] == "websocket.disconnect":
                return
            await send({"type": "websocket.send", "text": "echo:" + message["text"]})
    await send({
        "type": "http.response.start",
        "status": 200,
        "headers": [(b"content-type", b"text/event-stream")],
    })
    for n in range(3):
        chunk = f"data: {n}\\n\\n".encode()
        await send({"type": "http.response.body", "body": chunk, "more_body": True})
    await send({"type": "http.response.body", "body": b""})


service = app.asgi(name="service")(stream)


@app.realtime(name="talk")
def talk(message: str):
    if message == "many":
        return (word for word in ["a", "b", "c"])
    return {"heard": message}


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
def serve(workdir: Path, start_http_runner: Callable[[Path, str, str], Any]) -> Any:
    return partial(start_http_runner, workdir)


def test_endpoint_maps_body_and_query_to_arguments_and_models_to_json(serve: Any) -> None:
    runner = serve("handlers:count", "endpoint")
    assert runner.reply() == {"type": "loaded"}

    response = runner.client.post("/word-count", json={"text": "run python on lazycloud"})
    assert (response.status_code, response.json()) == (200, {"words": 4})
    assert response.headers["content-type"] == "application/json"

    response = runner.client.post(
        "/word-count", params={"scale": "2"}, json={"args": ["a b"], "kwargs": {}}
    )
    assert response.json() == {"words": 4}

    assert runner.client.post("/", content=b"[1]").json() == {
        "error": "request payload must be a JSON object"
    }
    assert runner.client.post("/", content=b"{").status_code == 400
    code, _, _ = runner.close()
    assert code == 0


def test_endpoint_results_map_to_responses(serve: Any) -> None:
    runner = serve("handlers:shapes", "endpoint")
    runner.reply()
    expected = {
        "text": (200, "text/plain; charset=utf-8", b"hello"),
        "bytes": (200, "application/octet-stream", b"\x00\x01"),
        "created": (201, "application/json", b'{"made": true}'),
        "pair": (200, "application/json", b'["a", "b"]'),
        "informational": (
            502,
            "application/json",
            b'{"error": "endpoint returned an informational response without a final response"}',
        ),
        "none": (200, "application/json", b"null"),
        "boom": (500, "application/json", b'{"error": "RuntimeError: exploded"}'),
    }
    for kind, (status, content_type, body) in expected.items():
        response = runner.client.get("/", params={"kind": kind})
        assert (response.status_code, response.headers["content-type"], response.content) == (
            status,
            content_type,
            body,
        ), kind
        if kind == "created":
            assert response.headers["x-made"] == "yes"


def test_async_endpoint_is_awaited(serve: Any) -> None:
    runner = serve("handlers:later", "endpoint")
    runner.reply()
    assert runner.client.post("/", json={"value": "7"}).json() == {"value": 7}


def test_asgi_streams_events_and_upgrades_websockets(serve: Any) -> None:
    runner = serve("handlers:service", "asgi")
    assert runner.reply() == {"type": "loaded"}

    with runner.client.stream("GET", "/events") as response:
        chunks = list(response.iter_text())
    assert "".join(chunks) == "data: 0\n\ndata: 1\n\ndata: 2\n\n"

    with unix_connect(runner.path, "ws://endpoint/ws") as ws:
        ws.send("hi")
        assert ws.recv(timeout=10) == "echo:hi"


def test_realtime_answers_each_message_and_iterables_send_several(serve: Any) -> None:
    runner = serve("handlers:talk", "realtime")
    runner.reply()
    with unix_connect(runner.path, "ws://endpoint/") as ws:
        ws.send("hello")
        assert json.loads(ws.recv(timeout=10)) == {"heard": "hello"}
        ws.send("many")
        assert [ws.recv(timeout=10) for _ in range(3)] == ["a", "b", "c"]


def test_failed_startup_reports_load_failed(serve: Any) -> None:
    runner = serve("handlers:failing_app", "asgi")
    reply = runner.reply()
    assert reply["type"] == "load_failed"
    assert reply["error"]["type"] == "StartupFailed"
