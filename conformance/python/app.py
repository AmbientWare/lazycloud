"""The workloads every language's conformance app has, written in Python."""

from __future__ import annotations

import filecmp
import json
import os
import subprocess
import sys
import threading
import time
import urllib.request
from collections.abc import Callable, Iterator
from dataclasses import dataclass, field
from datetime import UTC, date, datetime, timedelta, timezone
from pathlib import Path
from typing import Annotated, Any, Literal
from urllib.parse import parse_qs
from uuid import UUID, uuid4

from lazycloud._shared.lifecycle import LifecycleStartupContext, LifecycleTaskContext
from lazycloud.abstractions.artifact import ArtifactNotFoundError
from lazycloud.abstractions.endpoint import RealtimeContext
from lazycloud.abstractions.volume import CompletedPart, PresignedUrlMethod
from lazycloud.clients.api import ApiConnectionError, ApiError
from lazycloud.exceptions import FunctionNotDeployedError, RemoteTaskError, TaskCancelledError
from lazycloud.session.deployment import DeploymentClient
from pydantic import BaseModel, Field

import lazycloud
from lazycloud import schema

app = lazycloud.App("conformance")
released = lazycloud.App("conformance_release")

told_to_crash = Path(__file__).with_name("crash_on_load")
if told_to_crash.exists() and not lazycloud.env.is_local():
    while told_to_crash.exists():
        time.sleep(0.01)
    raise RuntimeError("told to crash")

IMAGE = lazycloud.Image(python_version="3.12")
SMALL: dict[str, Any] = {"image": IMAGE, "cpu": 0.125, "memory": "256Mi", "keep_warm": 1}
ONCE: dict[str, Any] = {**SMALL, "retries": 0}
VOLUME = lazycloud.Volume("conformance", mount_path="/data")


@app.function(**SMALL)
def add(a: int, b: int = 2) -> int:
    return a + b


@released.function(**SMALL, name="add", secrets=os.environ.get("CONFORMANCE_LACKING", "").split())
def step(n: int) -> int:
    return n + 1


@app.function(**SMALL)
def defaults(required: int, valued: int = 3, nulled: int | None = None) -> list[int | None]:
    return [required, valued, nulled]


@app.function(**SMALL)
def read(
    whole: int | None = None,
    number: float | None = None,
    flag: bool | None = None,
    word: str | None = None,
    day: date | None = None,
    at: datetime | None = None,
    key: UUID | None = None,
    tags: list[str] | None = None,
) -> dict[str, Any]:
    return {name: value for name, value in locals().items() if value is not None}


@app.function(**SMALL, inputs=schema.Schema({"file": schema.File()}))
def contents(file: Any) -> str:
    return file.read().hex()


@dataclass
class Line:
    sku: str
    quantity: int
    price: float


@dataclass
class Order:
    id: str
    lines: list[Line]
    placed_at: datetime
    note: str | None = None
    tags: dict[str, str] = field(default_factory=dict[str, str])
    priority: Literal["low", "high"] = "low"


@dataclass
class Receipt:
    order: str
    total: float
    placed_at: datetime
    tags: dict[str, str]
    priority: str
    note: str | None = None


@app.function(**SMALL)
def receipt(order: Order) -> Receipt:
    total = sum(line.quantity * line.price for line in order.lines)
    return Receipt(order.id, total, order.placed_at, order.tags, order.priority, order.note)


class Card(BaseModel):
    kind: Literal["card"] = Field(alias="type")
    expires: date


class Transfer(BaseModel):
    kind: Literal["transfer"] = Field(alias="type")


@app.function(**SMALL)
def pay(payment: Annotated[Card | Transfer, Field(discriminator="kind")]) -> Card | Transfer:
    return payment


@app.function(**SMALL)
def speak(text: str) -> None:
    print(f"said {text}")
    print(f"warned {text}", file=sys.stderr)


@app.function(**ONCE)
def fail(message: str) -> None:
    print("about to fail")
    raise ValueError(message)


@app.function(**ONCE)
def garbled() -> None:
    raise ValueError(b"bad \xff output".decode(errors="surrogateescape"))


@app.function(**ONCE)
def pick(index: int) -> int:
    return [10, 20, 30][index]


@app.function(**ONCE)
def opaque() -> Any:
    return threading.Lock()


@app.function(**ONCE)
def crash(code: int) -> None:
    os._exit(code)


@app.function(**SMALL)
def identity() -> dict[str, bool]:
    task = lazycloud.current_task_id()
    return {
        "task": bool(task),
        "root": lazycloud.current_root_task_id() == task,
        "credential": "LAZYCLOUD_TOKEN" in os.environ,
    }


def sockets_of_a_child() -> dict[str, int]:
    script = "env | grep -c ^LAZYCLOUD_.*_FD=; ls -l /proc/self/fd | grep -c socket:"
    seen = subprocess.run(["sh", "-c", script], capture_output=True, text=True).stdout.split()
    return {"named": int(seen[0]), "open": int(seen[1])}


@app.function(**SMALL)
def child() -> dict[str, int]:
    return sockets_of_a_child()


gate = threading.Barrier(3)


@app.function(
    **SMALL,
    concurrency=3,
    in_process=True,
    autoscaler=lazycloud.Autoscaler(max_containers=1, tasks_per_container=3),
)
def meet(name: str) -> str:
    print(f"{name} arrived")
    gate.wait()
    print(f"{name} left")
    print(f"{name} waved", file=sys.stderr)
    return name


started: list[LifecycleStartupContext] = []
attempts: dict[str, int] = {}


def on_start(context: LifecycleStartupContext) -> None:
    started.append(context)


def report(context: LifecycleTaskContext) -> None:
    attempts[context.task_id] = context.attempt_number
    known = all((context.workspace_name, context.container_id, context.container_hostname))
    timed = context.duration_seconds > 0
    own = context.root_task_id == context.task_id and not context.parent_task_id
    print(
        f"{context.hook.value} {context.attempt_number}/{context.max_attempts}"
        f" error={context.error_message or 'none'} retrying={str(context.retry_scheduled).lower()}"
        f" own={str(own).lower()} known={str(known).lower()} timed={str(timed).lower()}"
    )


def broken_hook(context: LifecycleTaskContext) -> None:
    raise RuntimeError("the hook is broken")


HOOKS: dict[str, Any] = {
    "on_start": on_start,
    "on_running": report,
    "on_success": report,
    "on_error": report,
    "on_retry": report,
    "on_failure": report,
    "on_finish": report,
}


@app.function(**SMALL, **HOOKS, retries=1)
def unsteady(failures: int) -> str:
    attempt = attempts[lazycloud.current_task_id()]
    if attempt <= failures:
        raise ValueError(f"attempt {attempt} fails")
    return f"attempt {attempt} succeeds"


@app.function(**SMALL, retry_delay_seconds=0.01)
def persistent() -> None:
    print("tried")
    raise ValueError("never works")


@app.function(**SMALL, timeout_seconds=3600)
def limited() -> bool:
    deadline = lazycloud.current_task_deadline()
    if deadline is None:
        return False
    # The platform's clock sets the deadline and this machine's reads it.
    left = deadline - datetime.now(UTC)
    return timedelta() < left < timedelta(hours=1, minutes=1)


TIMEOUTS = lazycloud.RetryPolicy(max_attempts=2, retry_on=("timeout",))


@app.function(**SMALL, retry_policy=TIMEOUTS, on_error=report, on_retry=report, on_failure=report)
def selective() -> None:
    print("tried")
    raise ValueError("not again")


@app.function(**SMALL, retry_policy=TIMEOUTS, timeout_seconds=1)
def late() -> None:
    print("tried")
    threading.Event().wait()


@app.function(**SMALL, on_success=[broken_hook, report])
def hooked() -> str:
    return "unharmed"


def refuse_to_start(context: LifecycleStartupContext) -> None:
    raise RuntimeError("no model")


@app.function(**ONCE, on_start=refuse_to_start)
def unready() -> None: ...


@app.function(**SMALL, on_start=on_start)
def prepared() -> dict[str, bool]:
    (context,) = started
    return {
        "workspace": bool(context.workspace_name),
        "container": bool(context.container_id),
        "hostname": bool(context.container_hostname),
        "handler": bool(context.handler),
    }


GREETING = "hello"


@app.endpoint(**ONCE, name="slow", timeout_seconds=30)
def slow() -> None:
    threading.Event().wait()


@app.endpoint(
    **ONCE, name="ready", methods=["GET"], secrets=["CONFORMANCE_SECRET"], on_start=on_start
)
def ready() -> dict[str, Any]:
    return {"started": len(started), "secret": bool(os.environ.get("CONFORMANCE_SECRET"))}


@app.endpoint(**ONCE, name="greet", methods=["GET", "POST"])
def greet(name: str = "you", times: int = 1) -> str:
    print(f"greeting {name}")
    if times < 1:
        raise ValueError("times must be positive")
    return " ".join([f"{GREETING} {name}"] * times)


@app.endpoint(**ONCE, name="price", route="/price")
def price(order: Order) -> dict[str, float]:
    return {"total": sum(line.quantity * line.price for line in order.lines)}


@app.endpoint(**ONCE, name="search", methods=["GET"])
def search(
    tags: list[str],
    zip: str | None = None,
    count: int = 1,
    exact: bool = False,
    untyped: list[Any] | None = None,
) -> dict[str, Any]:
    return {"zip": zip, "tags": tags, "count": count, "exact": exact, "untyped": untyped}


@app.endpoint(**ONCE, name="reply")
def reply(kind: str) -> Any:
    if kind == "bytes":
        return b"raw"
    if kind == "custom":
        return "<p>", 201, {"X-Kind": "custom", "content-type": "text/html"}
    if kind == "created":
        return {"made": True}, 201, {"X-Made": "yes"}
    if kind == "empty":
        return None, 204
    if kind == "informational":
        return "", 103
    if kind == "beyond":
        return "", 600
    if kind == "opaque":
        return threading.Lock()
    if kind == "child":
        return sockets_of_a_child()
    return None


async def _respond(send: Any, status: int, body: bytes, content_type: str) -> None:
    headers = [(b"content-type", content_type.encode())]
    await send({"type": "http.response.start", "status": status, "headers": headers})
    await send({"type": "http.response.body", "body": body})


async def _site(scope: Any, receive: Any, send: Any) -> None:
    if scope["type"] == "lifespan":
        while True:
            message = await receive()
            await send({"type": f"{message['type']}.complete"})
            if message["type"] == "lifespan.shutdown":
                return
    if scope["type"] == "websocket":
        await receive()
        await send({"type": "websocket.accept"})
        while (message := await receive())["type"] != "websocket.disconnect":
            await send({"type": "websocket.send", "text": f"echo {message['text']}"})
        return
    match scope["method"], scope["path"]:
        case "GET", "/about":
            print("asked about")
            print("careful", file=sys.stderr)
            await _respond(send, 200, b"about this site", "text/plain")
        case "POST", "/upload":
            size, more = 0, True
            while more:
                message = await receive()
                size += len(message.get("body", b""))
                more = message.get("more_body", False)
            await _respond(send, 201, str(size).encode(), "text/plain")
        case "GET", "/broken":
            print("breaking")
            raise RuntimeError("broken")
        case "GET", "/cut":
            await send({"type": "http.response.start", "status": 200, "headers": []})
            await send({"type": "http.response.body", "body": b"half", "more_body": True})
            raise RuntimeError("broken")
        case "GET", "/query":
            await _respond(send, 200, scope["query_string"], "text/plain")
        case "GET", "/caller":
            await _respond(send, 200, scope["client"][0].encode(), "text/plain")
        case "GET", "/events":
            headers = [(b"content-type", b"text/event-stream")]
            await send({"type": "http.response.start", "status": 200, "headers": headers})
            await send({"type": "http.response.body", "body": b"data: 0\n\n", "more_body": True})
            await receive()
        case "POST", path if path.startswith("/shelves/"):
            item = json.loads((await receive())["body"])
            tags = parse_qs(scope["query_string"].decode()).get("tags", [])
            shelved: dict[str, Any] = {
                "shelf": path.removeprefix("/shelves/"),
                "tags": tags,
                "item": item,
            }
            await _respond(send, 201, json.dumps(shelved).encode(), "application/json")
        case "GET", path if path.startswith("/stamps/"):
            query = parse_qs(scope["query_string"].decode())
            headers = {name.decode().lower(): value.decode() for name, value in scope["headers"]}
            stamp: dict[str, list[str]] = {
                "path": path.removeprefix("/stamps/").split("/"),
                "query": [*query["since"], *query["exact"]],
                "header": [headers["x-seen"], headers["x-quiet"]],
            }
            await _respond(send, 200, json.dumps(stamp).encode(), "application/json")
        case _:
            await _respond(send, 404, b"no such page", "text/plain")


site = app.asgi(name="site", image=IMAGE, cpu=0.125, memory="256Mi", concurrency=8)(_site)


both_sockets = threading.Barrier(2)


def falter() -> Iterator[int]:
    yield 1
    raise ValueError("broken")


@app.realtime(name="chat", image=IMAGE, cpu=0.125, memory="256Mi", concurrency=8)
def chat(context: RealtimeContext, message: str) -> Any:
    if message == "falter":
        return falter()
    if message.startswith("note "):
        print(f"noted {message.removeprefix('note ')}")
        return None
    if message == "caller":
        headers = {
            name.decode().lower(): value.decode() for name, value in context.scope["headers"]
        }
        (room,) = parse_qs(context.scope["query_string"].decode())["room"]
        return f"{headers['x-caller']} in {room}"
    if message == "meet":
        both_sockets.wait()
        return "met"
    if message == "raw":
        return b"raw too"
    if message == "time":
        return {"at": datetime(2026, 1, 2, 3, 4, 5, tzinfo=timezone(timedelta(hours=2)))}
    if message == "break":
        raise ValueError("broken")
    if message == "count":
        return (f"{n}" for n in range(3))
    if message == "object":
        return {"heard": message}
    return f"heard {message}"


@app.realtime(name="receipts", image=IMAGE, cpu=0.125, memory="256Mi")
def receipts(order: Order) -> dict[str, float]:
    return price.local(order)


@app.function(**SMALL)
def lineage() -> dict[str, bool]:
    child = parentage.spawn()
    seen = child.get()
    client = DeploymentClient()
    submitted: Any = client.submit(client.get("parentage", app="conformance")).result(wait=True)
    return {
        "root": seen["root"] == lazycloud.current_task_id(),
        "parent": str(child.task.get().parent_task_id) == lazycloud.current_task_id(),
        "task": seen["task"] == child.task_id,
        "submitted": submitted["root"] == lazycloud.current_task_id(),
    }


@app.function(**SMALL)
def parentage() -> dict[str, str]:
    return {"task": lazycloud.current_task_id(), "root": lazycloud.current_root_task_id()}


@app.function(**SMALL)
def add_groups(groups: dict[str, list[int]]) -> int:
    return sum(sum(group) for group in groups.values())


@app.function(**SMALL)
def uncalled() -> bool:
    ghost = lazycloud.App("conformance_absent").function(name="ghost")(parentage.local)
    try:
        ghost.spawn()
    except FunctionNotDeployedError:
        return True
    return False


@app.function(**SMALL)
def calls() -> dict[str, Any]:
    spawned = add.spawn(1, 1)
    first = spawned.get()
    other = add.spawn(3, 4)
    chained = add.spawn(spawned, b=other)
    nested = add_groups.spawn({"both": [spawned, other], "again": [spawned]})
    again = spawned.rerun()
    reached = lazycloud.Task.from_id(spawned.task_id)
    broken = fail.spawn("deliberate")
    try:
        broken.get()
        raised, line = "", ""
    except RemoteTaskError as exc:
        raised, line = exc.message, str(exc)
    named = line.startswith(f"task {broken.task_id} failed: ") and line.endswith("deliberate")
    return {
        "remote": add.remote(20, b=22),
        "local": add.local(2, 3),
        "spawned": first,
        "chained": chained.get(),
        "nested": nested.get(),
        "mapped": list(add.map([(1, 1), (2, 2), 3])),
        "spawn_mapped": lazycloud.FunctionCall.gather(*add.spawn_map([(4, 4), 5])),
        "rerun": [again.get(), again.task_id != spawned.task_id],
        "from_id": reached.get().status.value,
        "finished": spawned.result().ok,
        "failed": [broken.result().status.value, raised, named and "\n" not in line],
        "output": broken.output(),
        "logs": [f"{entry.stream.value}: {entry.data}" for entry in broken.logs()][:1],
    }


def outcome(value: object) -> object:
    return "failed" if isinstance(value, RemoteTaskError) else value


@app.function(**SMALL)
def failures() -> dict[str, Any]:
    inputs = [0, 7, 2]
    try:
        lazycloud.FunctionCall.gather(*pick.spawn_map(inputs))
        gather_failed = False
    except RemoteTaskError:
        gather_failed = True
    return {
        "mapped": [outcome(value) for value in pick.map(inputs, return_exceptions=True)],
        "gather_failed": gather_failed,
    }


endings = lazycloud.Map("conformance/endings")


def on_stop(context: LifecycleStartupContext) -> None:
    endings[context.container_id] = endings.get(context.container_id, 0) + 1


def broken_stop(context: LifecycleStartupContext) -> None:
    raise RuntimeError("the hook is broken")


@app.function(**SMALL, on_stop=[broken_stop, on_stop])
def parting() -> None:
    print("working")


@app.endpoint(**ONCE, name="closing", methods=["GET"], on_stop=[broken_stop, on_stop])
def closing() -> str:
    return os.environ["CONTAINER_ID"]


@app.function(**SMALL)
def leaving() -> dict[str, Any]:
    call = parting.spawn()
    call.get()
    container = str(call.task.get().container_id)
    attached = lazycloud.Container(container).attach(hide_logs=True)
    return {"output": attached.output, "stopped": endings.get(container)}


@app.function(**SMALL)
def cancelling() -> str:
    call = wait_forever.spawn()
    call.cancel()
    try:
        call.get()
    except TaskCancelledError:
        return call.result(wait=True).status.value
    return "not cancelled"


@app.function(**SMALL)
def wait_forever() -> None:
    threading.Event().wait()


@app.function(**SMALL)
def watching() -> dict[str, bool]:
    seen: list[tuple[str, bool]] = []
    with lazycloud.progress(lambda task_id, pending: seen.append((task_id, pending is not None))):
        call = woken.spawn()
        call.get()
    return {"told": seen[0] == (call.task_id, True), "cleared": seen[-1] == (call.task_id, False)}


@app.function(**SMALL)
def woken() -> None:
    return None


@app.function(**SMALL)
def call_out(target: str, name: str, a: int, b: int) -> object:
    client = DeploymentClient()
    return client.submit(client.get(name, app=target), a, kwargs={"b": b}).result(wait=True)


@app.function(**SMALL)
def call_total() -> object:
    client = DeploymentClient()
    total = client.get("total", app="conformance_reference")
    return client.submit(total, 1, 2, 3).result(wait=True)


@app.function(**SMALL)
def exchange() -> dict[str, Any]:
    client = DeploymentClient()
    held: dict[str, Any] = {"count": 3, "ratio": 0.5, "none": None, "words": ["é", "✓"]}
    values, jobs = lazycloud.Map("conformance/exchange"), lazycloud.Queue("conformance/exchange")
    values["mine"] = held
    jobs.put(held)
    answer = client.get("answer", app="conformance_reference")
    seen: Any = client.submit(answer, "conformance/exchange").result(wait=True)
    return {"seen": seen == [held, held], "value": values["theirs"], "job": jobs.pop()}


@app.function(**SMALL, cron="@yearly")
def tick(name: str = "clock") -> str:
    return f"{name} ticked"


@app.function(**SMALL)
def queues() -> dict[str, Any]:
    queue = lazycloud.Queue("conformance/jobs one")
    before: list[Any] = [queue.pop(), queue.peek(), queue.empty(), len(queue)]
    queue.put({"kind": "train", "shape": [1, 2]})
    queue.put(["deploy", 9007199254740993])
    queue.put(None)
    held: list[Any] = [len(queue), queue.empty(), queue.peek()]
    taken: list[Any] = [queue.pop(), queue.pop(), queue.pop()]
    queue.put(None)
    nothing = object()
    found = [queue.pop(nothing) is not nothing, queue.pop(nothing) is not nothing]
    try:
        queue.put(float("nan"))
        refused = False
    except ValueError:
        refused = True
    queue.put("left over")
    queue.delete()
    return {
        "before": before,
        "held": held,
        "taken": taken,
        "found": found,
        "refused": refused,
        "deleted": len(queue),
    }


@app.function(**SMALL)
def maps() -> dict[str, Any]:
    values = lazycloud.Map("conformance/cache")
    values["a/b"] = {"value": [1, 2]}
    values["plain"] = "text"
    values.set("kept", 1, ttl=3600)
    read: list[Any] = [
        values["a/b"],
        values.get("plain"),
        values.get("missing"),
        "missing" in values,
    ]
    held: list[Any] = [sorted(values), len(values)]
    del values["a/b"]
    items = dict(values.items())
    values.set("brief", 1, ttl=1)
    polls = 0
    while "brief" in values and polls < 200:
        polls += 1
        threading.Event().wait(0.05)
    expired = "brief" not in values
    values.delete()
    return {
        "read": read,
        "held": held,
        "items": items,
        "expired": expired,
        "deleted": len(values),
    }


def refusal(action: Callable[[], object]) -> str:
    try:
        action()
    except Exception as error:
        for cause in (error, error.__cause__):
            if isinstance(cause, ApiError):
                return cause.code.value if cause.code else str(cause.status_code)
            if isinstance(cause, ApiConnectionError):
                return "unanswered"
        return "refused"
    return "accepted"


@app.function(**SMALL)
def volumes() -> dict[str, Any]:
    volume = lazycloud.Volume("conformance-files")
    volume.create()
    volume.write_text("notes/a.txt", "alpha")
    volume.write_bytes("notes/b.bin", b"\x00\x01")
    listed: list[list[Any]] = [
        [item.path, item.size, item.is_dir] for item in volume.list_path("notes")
    ]
    volume.move("notes/a.txt", "moved/a.txt")
    missing = refusal(lambda: volume.stat("notes/a.txt"))
    outside = [
        refusal(lambda: volume.write_text("/etc/outside.txt", "")),
        refusal(lambda: volume.write_text("../outside.txt", "")),
        refusal(lambda: volume.write_text("a/../../outside.txt", "")),
        refusal(lambda: volume.remove("../outside.txt")),
    ]
    copy = volume.get("moved/a.txt", f"/tmp/{uuid4()}/a.txt")
    tree = Path("/tmp") / str(uuid4())
    (tree / "sub").mkdir(parents=True)
    (tree / "one.txt").write_text("1")
    (tree / "sub" / "two.txt").write_text("2")
    (tree / "gone").symlink_to("removed")
    volume.put(tree, "tree")
    large = tree / "large.bin"
    with large.open("wb") as file:
        file.writelines(bytes([n]) * (1 << 20) for n in range(65))
    volume.put(large, "large.bin")
    fetched = volume.get("large.bin", tree / "fetched.bin")
    seen: dict[str, Any] = {
        "listed": listed,
        "root": volume.list(),
        "large": [fetched.stat().st_size, filecmp.cmp(large, fetched, shallow=False)],
        "read": [volume.read_text("moved/a.txt"), list(volume.read_bytes("notes/b.bin"))],
        "size": volume.stat("notes/b.bin").size,
        "missing": missing,
        "outside": outside,
        "copied": copy.read_text(),
        "removed": sorted(volume.remove("tree")),
    }
    volume.delete()
    return seen


def _send(url: str, body: bytes) -> str:
    request = urllib.request.Request(url, data=body, method="PUT")
    with urllib.request.urlopen(request) as response:
        return response.headers["ETag"]


def _fetch(url: str) -> bytes:
    with urllib.request.urlopen(url) as response:
        return response.read()


@app.function(**SMALL)
def presigned() -> dict[str, Any]:
    volume = lazycloud.Volume("conformance-links")
    volume.create()
    _send(volume.presigned_url("put.txt", method=PresignedUrlMethod.PutObject).url, b"sent")
    body = b"p" * (5 << 20) + b"tail"
    plan = volume.create_multipart_upload("parts.bin", file_size=len(body), chunk_size=5 << 20)
    parts = [CompletedPart(p.number, _send(p.url, body[p.start : p.end])) for p in plan.parts]
    volume.complete_multipart_upload(plan.upload_id, "parts.bin", parts)
    dropped = volume.create_multipart_upload("dropped.bin", file_size=1)
    volume.abort_multipart_upload(dropped.upload_id, "dropped.bin")
    seen: dict[str, Any] = {
        "read": volume.read_text("put.txt"),
        "parts": len(parts),
        "whole": _fetch(volume.presigned_url("parts.bin").url) == body,
        "files": volume.list(),
    }
    volume.delete()
    return seen


@app.function(**SMALL, volumes=[VOLUME])
def mounted(text: str) -> dict[str, str]:
    Path("/data/inside.txt").write_text(text)
    return {"mount": Path("/data/inside.txt").read_text(), "api": VOLUME.read_text("inside.txt")}


@app.function(
    **SMALL,
    secrets=["BUCKET_KEY", "BUCKET_SECRET"],
    volumes=[
        lazycloud.CloudBucket(
            "conformance-bucket",
            "/bucket",
            lazycloud.CloudBucketConfig(
                access_key="BUCKET_KEY",
                secret_key="BUCKET_SECRET",
                endpoint=os.environ.get("CONFORMANCE_BUCKET_ENDPOINT", "https://bucket.example"),
                region=os.environ.get("CONFORMANCE_BUCKET_REGION", "us-east-1"),
                bucket=os.environ.get("CONFORMANCE_BUCKET", "conformance"),
                prefix="conformance/",
                force_path_style=True,
            ),
        )
    ],
)
def bucket(text: str) -> str:
    Path("/bucket/inside.txt").write_text(text)
    return Path("/bucket/inside.txt").read_text()


@app.function(**SMALL)
def artifacts() -> dict[str, Any]:
    folder = Path("/tmp") / str(uuid4()) / "plots"
    folder.mkdir(parents=True)
    report_file = folder / "report.txt"
    report_file.write_text("quarterly")
    artifact = lazycloud.Artifact.file(report_file)
    saved = artifact.save()
    seen: dict[str, Any] = {
        "saved": [saved.filename, saved.task_id == lazycloud.current_task_id()],
        "size": artifact.stat().size,
        "public": _fetch(artifact.public_url(expires=60)).decode(),
        "folder": lazycloud.Artifact(path=folder).save().filename,
        "exists": artifact.exists(),
        "types": {
            name: lazycloud.Artifact.from_id(
                lazycloud.Artifact.from_bytes(b"x", name=name).save().artifact_id
            )
            .info()
            .content_type
            for name in (
                "notes.md",
                "table.csv",
                "all.tar",
                "all.gz",
                "data.parquet",
                "clip.mkv",
                "PAGE.HTML",
                "blob",
            )
        },
    }
    artifact.delete()
    try:
        artifact.delete()
        gone = False
    except ArtifactNotFoundError:
        gone = True
    return {**seen, "deleted": not artifact.exists(), "gone": gone}


@app.function(**SMALL, secrets=["CONFORMANCE_SECRET"])
def secrets() -> dict[str, bool]:
    value = os.environ["CONFORMANCE_SECRET"]
    print(f"the secret is {value}")
    return {"same": lazycloud.Secret("CONFORMANCE_SECRET").get() == value}


worker = app.pod(
    name="worker", image=IMAGE, cpu=0.125, memory="256Mi", command=["sleep", "infinity"]
)
held = app.pod(name="held", image=IMAGE, cpu=0.125, memory="256Mi", command=["sleep", "infinity"])
scratch = app.sandbox(name="scratch", image=IMAGE, cpu=0.125, memory="256Mi", ports=[8000])


@app.function(**SMALL)
def pods() -> dict[str, Any]:
    created = worker.create(timeout_seconds=600)
    ran = worker.run("sh", "-c", "echo ran; exit 3")
    ended = lazycloud.Container(ran.container_id).attach(hide_logs=True)
    return {
        "terminated": created.terminate(),
        "ran": [ended.output, ended.exit_code],
    }


@app.function(**SMALL)
def sandboxes() -> dict[str, Any]:
    box = scratch.create()
    try:
        ran = box.run(["sh", "-c", "echo out; echo err >&2; exit 3"], env={"A": "b"})
        sleeper = box.process.exec("sleep", "infinity")
        listed = any(item.pid == sleeper.pid for item in box.list_processes())
        sleeper.kill()
        local = Path("/tmp") / f"{uuid4()}.txt"
        local.write_text("alpha beta\nbeta\n")
        box.fs.create_directory("data/nested")
        box.fs.upload_file(local, "data/notes.txt")
        found = box.fs.find_in_files("data", "beta")
        box.fs.replace_in_files("data", "beta", "gamma")
        box.fs.download_file("data/notes.txt", local)
        entries = sorted((item.name, item.is_dir) for item in box.fs.list_files("data"))
        size = box.fs.stat_file("data/notes.txt").size
        box.fs.delete_file("data/notes.txt")
        missing = refusal(lambda: box.fs.read_bytes("data/notes.txt"))
        box.fs.delete_directory("data")
        left = [item.name for item in box.fs.list_files(".")]
        url = box.expose_port(8000)
        return {
            "ran": [ran.stdout, ran.stderr, ran.exit_code],
            "killed": [listed, sleeper.wait()],
            "entries": entries,
            "size": size,
            "found": [len(item.matches) for item in found.files],
            "replaced": local.read_text(),
            "deleted": "data" not in left,
            "missing": missing,
            "urls": box.list_urls() == {8000: url},
            "connected": scratch.connect(box.container_id).run("echo again").stdout,
        }
    finally:
        box.terminate()


@app.function(**SMALL)
def images() -> dict[str, Any]:
    image = lazycloud.Image(python_version="3.12").add_commands(
        [f"echo {lazycloud.current_task_id()} > /built"]
    )
    before = image.verify()
    built = image.build()
    if not built.success:
        raise RuntimeError(built.error)
    after = image.verify()
    listed = built.image_id in [item.id for item in lazycloud.Image.list()]
    by_id = lazycloud.Image.from_id(built.image_id)
    reused = by_id.verify()
    image.delete()
    return {
        "before": [before.valid, before.exists],
        "after": after.exists,
        "listed": listed,
        "reused": reused.exists,
        "deleted": not by_id.verify().valid,
    }


@app.function(**SMALL)
def broken_image() -> dict[str, bool]:
    image = lazycloud.Image(python_version="3.12").add_commands(["echo no such tool >&2; exit 9"])
    built = image.build()
    return {"built": built.success, "why": bool(built.error)}


@app.function(cpu=0.125, memory="256Mi", keep_warm=1)
def default_image() -> dict[str, bool]:
    certificates = Path("/etc/ssl/certs/ca-certificates.crt")
    return {"linux": sys.platform == "linux", "certificates": certificates.exists()}


EDITION = {"EDITION": os.environ.get("CONFORMANCE_EDITION", "first")}


@app.function(**SMALL, env=EDITION)
def spare() -> str:
    return os.environ["EDITION"]


@app.endpoint(**ONCE, name="edition", methods=["GET"], env=EDITION)
def edition() -> str:
    return os.environ["EDITION"]
