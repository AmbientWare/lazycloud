"""The workloads every language's conformance app has, written in Python."""

from __future__ import annotations

import contextlib
import filecmp
import io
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
from functools import partial
from pathlib import Path
from typing import Annotated, Any, Literal
from urllib.parse import parse_qs
from uuid import UUID, uuid4

from pydantic import BaseModel, Field, NaiveDatetime

import lazycloud
from lazycloud import AttemptContext, StartupContext, schema

app = lazycloud.App("conformance")
released = lazycloud.App("conformance_release")

told_to_crash = Path(__file__).with_name("crash_on_load")
if told_to_crash.exists() and not lazycloud.is_local():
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
def tally(start: int, /, *values: int, scale: int = 1) -> int:
    return (start + sum(values)) * scale


@app.function(**SMALL)
def read(
    whole: int | None = None,
    number: float | None = None,
    flag: bool | None = None,
    word: str | None = None,
    day: date | None = None,
    at: datetime | None = None,
    clock: NaiveDatetime | None = None,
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
def hidden_bytes() -> Any:
    return {"thumbnails": [b"raw"]}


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


started: list[StartupContext] = []
attempts: dict[str, int] = {}


def on_start(context: StartupContext) -> None:
    started.append(context)


def report(hook: str, context: AttemptContext) -> None:
    attempts[context.task_id] = context.attempt
    known = all((context.workspace, context.container_id, context.container_hostname))
    timed = context.duration > 0
    own = context.root_task_id == context.task_id and not context.parent_task_id
    print(
        f"{hook} {context.attempt}/{context.max_attempts}"
        f" error={context.error or 'none'} retrying={str(context.retrying).lower()}"
        f" own={str(own).lower()} known={str(known).lower()} timed={str(timed).lower()}"
    )


def on_running(context: AttemptContext) -> None:
    report("on_running", context)


def on_success(context: AttemptContext) -> None:
    report("on_success", context)


def on_error(context: AttemptContext) -> None:
    report("on_error", context)


def on_retry(context: AttemptContext) -> None:
    report("on_retry", context)


def on_failure(context: AttemptContext) -> None:
    report("on_failure", context)


def on_finish(context: AttemptContext) -> None:
    report("on_finish", context)


def broken_hook(context: AttemptContext) -> None:
    raise RuntimeError("the hook is broken")


HOOKS: dict[str, Any] = {
    "on_start": on_start,
    "on_running": on_running,
    "on_success": on_success,
    "on_error": on_error,
    "on_retry": on_retry,
    "on_failure": on_failure,
    "on_finish": on_finish,
}


@app.function(**SMALL, **HOOKS, retries=1)
def unsteady(failures: int) -> str:
    attempt = attempts[lazycloud.current_task_id()]
    if attempt <= failures:
        raise ValueError(f"attempt {attempt} fails")
    return f"attempt {attempt} succeeds"


@app.function(
    **SMALL,
    inputs=schema.Schema({"file": schema.File()}),
    on_running=on_running,
    retries=1,
    retry_delay=0.01,
)
def awaited(file: Any) -> str:
    return file.read().hex()


@app.function(**SMALL, retry_delay=0.01)
def persistent() -> None:
    print("tried")
    raise ValueError("never works")


@app.function(**SMALL, timeout=3600)
def limited() -> bool:
    deadline = lazycloud.current_task_deadline()
    if deadline is None:
        return False
    # The platform's clock sets the deadline and this machine's reads it.
    left = deadline - datetime.now(UTC)
    return timedelta() < left < timedelta(hours=1, minutes=1)


TIMEOUTS = lazycloud.RetryPolicy(max_attempts=2, retry_on=("timeout",))


@app.function(
    **SMALL, retry_policy=TIMEOUTS, on_error=on_error, on_retry=on_retry, on_failure=on_failure
)
def selective() -> None:
    print("tried")
    raise ValueError("not again")


@app.function(**SMALL, retry_policy=TIMEOUTS, timeout=1)
def late() -> None:
    print("tried")
    threading.Event().wait()


@app.function(**SMALL, on_success=[broken_hook, on_success])
def hooked() -> str:
    return "unharmed"


def refuse_to_start(context: StartupContext) -> None:
    raise RuntimeError("no model")


@app.function(**ONCE, on_start=refuse_to_start)
def unready() -> None: ...


@app.function(**SMALL, on_start=on_start)
def prepared() -> dict[str, bool]:
    (context,) = started
    return {
        "workspace": bool(context.workspace),
        "container": bool(context.container_id),
        "hostname": bool(context.container_hostname),
        "handler": bool(context.handler),
    }


GREETING = "hello"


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
    if kind == "signed":
        request = lazycloud.current_request()
        return f"{request.headers['x-signature'][0]} {request.body.decode()}"
    if kind == "custom":
        return lazycloud.Reply("<p>", 201, {"X-Kind": "custom", "content-type": "text/html"})
    if kind == "created":
        return lazycloud.Reply({"made": True}, 201, {"X-Made": "yes"})
    if kind == "pair":
        return lazycloud.Reply((10, 200), 202)
    if kind == "empty":
        return None, 204
    if kind == "informational":
        return lazycloud.Reply("", 103)
    if kind == "beyond":
        return lazycloud.Reply("", 600)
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


site = app.web(name="site", image=IMAGE, cpu=0.125, memory="256Mi", concurrency=8)(_site)


both_sockets = threading.Barrier(2)


def falter() -> Iterator[int]:
    yield 1
    raise ValueError("broken")


@app.realtime(name="chat", image=IMAGE, cpu=0.125, memory="256Mi", concurrency=8)
def chat(context: lazycloud.RealtimeContext, message: str) -> Any:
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
        return map(str, range(3))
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
    submitted: Any = lazycloud.Workloads("conformance").submit("parentage").get()
    return {
        "root": seen["root"] == lazycloud.current_task_id(),
        "parent": child.info().parent_task_id == lazycloud.current_task_id(),
        "task": seen["task"] == child.id,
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
    except lazycloud.FunctionNotDeployedError:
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
    reached = lazycloud.task_from_id(spawned.id)
    broken = fail.spawn("deliberate")
    try:
        broken.get()
        raised, line = "", ""
    except lazycloud.RemoteTaskError as exc:
        raised, line = exc.message, str(exc)
    named = line.startswith(f"task {broken.id} failed: ") and line.endswith("deliberate")
    return {
        "remote": add.remote(20, b=22),
        "local": add.local(2, 3),
        "spawned": first,
        "chained": chained.get(),
        "nested": nested.get(),
        "mapped": list(add.map([(1, 1), (2, 2), 3])),
        "spawn_mapped": lazycloud.gather(*add.spawn_map([(4, 4), 5])),
        "rerun": [again.get(), again.id != spawned.id],
        "from_id": reached.wait().task.status.value,
        "finished": spawned.result().error is None,
        "failed": [broken.result().task.status.value, raised, named and "\n" not in line],
        "output": broken.output(),
        "logs": [f"{entry.stream.value}: {entry.data}" for entry in broken.logs()][:1],
    }


def outcome(value: object) -> object:
    return "failed" if isinstance(value, lazycloud.RemoteTaskError) else value


@app.function(**SMALL)
def failures() -> dict[str, Any]:
    inputs = [0, 7, 2]
    try:
        lazycloud.gather(*pick.spawn_map(inputs))
        gather_failed = False
    except lazycloud.RemoteTaskError:
        gather_failed = True
    return {
        "mapped": [outcome(value) for value in pick.map(inputs, return_exceptions=True)],
        "gather_failed": gather_failed,
    }


endings = lazycloud.Map("conformance/endings")


def on_stop(context: StartupContext) -> None:
    endings[context.container_id] = endings.get(context.container_id, 0) + 1


def broken_stop(context: StartupContext) -> None:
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
    container = call.info().container_id
    assert container is not None
    output, _ = attached(container)
    return {"output": output, "stopped": endings.get(container)}


def attached(container: str) -> tuple[str, int | None]:
    with contextlib.redirect_stderr(io.StringIO()) as output, lazycloud.remote_output():
        ended = lazycloud.Container(container).attach()
    return output.getvalue(), ended.exit_code


@app.function(**SMALL)
def cancelling() -> str:
    call = wait_forever.spawn()
    call.cancel()
    try:
        call.get()
    except lazycloud.TaskCancelledError:
        return call.wait().task.status.value
    return "not cancelled"


@app.function(**SMALL)
def wait_forever() -> None:
    threading.Event().wait()


watchers = lazycloud.Map("conformance/watchers")


@app.function(**SMALL)
def watching() -> dict[str, bool]:
    seen: list[tuple[str, bool]] = []
    told = lazycloud.current_task_id()

    def report(pending: lazycloud.PendingProgress) -> None:
        seen.append((pending.task_id, bool(pending.reason)))
        watchers[told] = True

    blocker = watcher_told.spawn(told)
    with lazycloud.progress(report):
        call = woken.spawn(blocker)
        call.get()
    return {"told": seen[0] == (call.id, True), "cleared": seen[-1] == (call.id, False)}


@app.function(**SMALL)
def watcher_told(name: str) -> bool:
    # A call that depends on this one stays queued until its caller was told
    # why, however slowly the caller gets to waiting.
    while name not in watchers:
        time.sleep(0.01)
    return True


@app.function(**SMALL)
def woken(told: bool) -> bool:
    return told


@app.function(**SMALL)
def exchange() -> dict[str, Any]:
    held: dict[str, Any] = {"count": 3, "ratio": 0.5, "none": None, "words": ["é", "✓"]}
    values, jobs = lazycloud.Map("conformance/exchange"), lazycloud.Queue("conformance/exchange")
    values["mine"] = held
    jobs.put(held)
    reference = lazycloud.Workloads("conformance_reference")
    seen: Any = reference.submit("answer", "conformance/exchange").get()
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
    refused = [refusal(partial(queue.put, value)) for value in (float("nan"), {"raw": b"raw"})]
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
    refused = refusal(lambda: values.set("raw", [b"raw"]))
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
        "refused": refused,
        "expired": expired,
        "deleted": len(values),
    }


def refusal(action: Callable[[], object]) -> str:
    try:
        action()
    except lazycloud.ApiError as error:
        return error.code.value if error.code else str(error.status_code)
    except lazycloud.ApiConnectionError:
        return "unanswered"
    except Exception:
        return "refused"
    return "accepted"


@app.function(**SMALL)
def volumes() -> dict[str, Any]:
    volume = lazycloud.Volume("conformance-files")
    volume.create()
    volume.files.write("notes/a.txt", b"alpha")
    volume.files.write("notes/b.bin", b"\x00\x01")
    listed: list[list[Any]] = [
        [item.path, item.size_bytes, item.is_dir] for item in volume.files.list("notes")
    ]
    volume.files.move("notes/a.txt", "moved/a.txt")
    missing = refusal(lambda: volume.files.stat("notes/a.txt"))
    outside = [
        refusal(lambda: volume.files.write("/etc/outside.txt", b"")),
        refusal(lambda: volume.files.write("../outside.txt", b"")),
        refusal(lambda: volume.files.write("a/../../outside.txt", b"")),
        refusal(lambda: volume.files.delete("../outside.txt")),
    ]
    whole = [
        refusal(partial(volume.files.delete, path))
        for path in ("", ".", "./", "notes/..", "/", "..")
    ]
    tree = Path("/tmp") / str(uuid4())
    (tree / "sub").mkdir(parents=True)
    copy = tree.with_name(f"{tree.name}.txt")
    volume.files.download("moved/a.txt", copy)
    (tree / "one.txt").write_text("1")
    (tree / "sub" / "two.txt").write_text("2")
    (tree / "gone").symlink_to("removed")
    volume.files.upload(tree, "tree")
    large = tree / "large.bin"
    with large.open("wb") as file:
        file.writelines(bytes([n]) * (1 << 20) for n in range(65))
    volume.files.upload(large, "large.bin")
    fetched = tree / "fetched.bin"
    volume.files.download("large.bin", fetched)
    seen: dict[str, Any] = {
        "listed": listed,
        "root": [item.path for item in volume.files.list()],
        "large": [fetched.stat().st_size, filecmp.cmp(large, fetched, shallow=False)],
        "read": [volume.files.read("moved/a.txt").decode(), list(volume.files.read("notes/b.bin"))],
        "size": volume.files.stat("notes/b.bin").size_bytes,
        "missing": missing,
        "outside": outside,
        "whole": whole,
        "copied": copy.read_text(),
        "removed": sorted(volume.files.delete("tree")),
    }
    volume.delete()
    return seen


def _send(url: str, body: bytes) -> str:
    request = urllib.request.Request(url, data=body, method="PUT")
    with urllib.request.urlopen(request) as response:
        return response.headers["ETag"]


def _section(body: bytes, part: lazycloud.UploadPart) -> bytes:
    return body[part.offset : part.offset + part.size_bytes]


def _fetch(url: str) -> bytes:
    with urllib.request.urlopen(url) as response:
        return response.read()


@app.function(**SMALL)
def presigned() -> dict[str, Any]:
    volume = lazycloud.Volume("conformance-links")
    volume.create()
    _send(volume.presigned_url("put.txt", method="put").url, b"sent")
    body = b"p" * (5 << 20) + b"tail"
    plan = volume.create_multipart_upload("parts.bin", len(body), part_size=5 << 20)
    parts = [
        lazycloud.CompletedPart(number=part.number, etag=_send(part.url, _section(body, part)))
        for part in plan.parts
    ]
    volume.complete_multipart_upload("parts.bin", plan.upload_id, parts)
    dropped = volume.create_multipart_upload("dropped.bin", 1)
    volume.abort_multipart_upload("dropped.bin", dropped.upload_id)
    seen: dict[str, Any] = {
        "read": volume.files.read("put.txt").decode(),
        "parts": len(parts),
        "whole": _fetch(volume.presigned_url("parts.bin").url) == body,
        "files": [item.path for item in volume.files.list()],
    }
    volume.delete()
    return seen


@app.function(**SMALL, volumes=[VOLUME])
def mounted(text: str) -> dict[str, str]:
    Path("/data/inside.txt").write_text(text)
    return {
        "mount": Path("/data/inside.txt").read_text(),
        "api": VOLUME.files.read("inside.txt").decode(),
    }


@app.function(
    **SMALL,
    secrets=["BUCKET_KEY", "BUCKET_SECRET"],
    volumes=[
        lazycloud.CloudBucket(
            "conformance-bucket",
            "/bucket",
            access_key="BUCKET_KEY",
            secret_key="BUCKET_SECRET",
            endpoint=os.environ.get("CONFORMANCE_BUCKET_ENDPOINT", "https://bucket.example"),
            region=os.environ.get("CONFORMANCE_BUCKET_REGION", "us-east-1"),
            bucket=os.environ.get("CONFORMANCE_BUCKET", "conformance"),
            prefix="conformance/",
            force_path_style=True,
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
    artifact = lazycloud.Artifact(report_file).save()
    saved = artifact.info()
    seen: dict[str, Any] = {
        "saved": [saved.filename, saved.task_id == lazycloud.current_task_id()],
        "size": saved.size_bytes,
        "public": _fetch(artifact.public_url(expires=60).url).decode(),
        "folder": lazycloud.Artifact(folder).save().info().filename,
        "exists": artifact.exists(),
        "types": {
            name: lazycloud.Artifact.from_bytes(b"x", name=name).save().info().content_type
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
    except lazycloud.ArtifactNotFoundError:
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
    created = worker.create(keep_warm=600)
    ran = worker.create(["sh", "-c", "echo ran; exit 3"])
    return {
        "terminated": refusal(created.stop) == "accepted",
        "ran": list(attached(ran.id)),
    }


@app.function(**SMALL)
def sandboxes() -> dict[str, Any]:
    box = scratch.create()
    try:
        ran = box.run(["sh", "-c", "echo out; echo err >&2; exit 3"], env={"A": "b"})
        sleeper = box.start(["sleep", "infinity"])
        listed = any(item.pid == sleeper.pid for item in box.processes())
        sleeper.kill()
        local = Path("/tmp") / f"{uuid4()}.txt"
        local.write_text("alpha beta\nbeta\n")
        box.files.create_dir("data/nested")
        box.files.upload(local, "data/notes.txt")
        found = box.files.find("data", "beta")
        box.files.replace("data", "beta", "gamma")
        box.files.download("data/notes.txt", local)
        entries = sorted((item.name, item.is_dir) for item in box.files.list("data"))
        size = box.files.stat("data/notes.txt").size_bytes
        box.files.delete("data/notes.txt")
        missing = refusal(lambda: box.files.read("data/notes.txt"))
        box.files.delete_dir("data")
        left = [item.name for item in box.files.list(".")]
        url = box.expose_port(8000)
        return {
            "ran": [ran.stdout, ran.stderr, ran.exit_code],
            "killed": [listed, sleeper.wait().exit_code],
            "entries": entries,
            "size": size,
            "found": [len(found.matches)],
            "replaced": local.read_text(),
            "deleted": "data" not in left,
            "missing": missing,
            "urls": box.urls() == {8000: url},
            "connected": lazycloud.connect_sandbox(box.id).run("echo again").stdout,
        }
    finally:
        box.stop()


@app.function(**SMALL)
def images() -> dict[str, Any]:
    image = lazycloud.Image(
        python_version="3.12", commands=[f"echo {lazycloud.current_task_id()} > /built"]
    )
    before = image.verify()
    built = image.build()
    after = image.verify()
    listed = built.id in [item.id for item in lazycloud.images()]
    by_id = lazycloud.Image(built.id)
    reused = by_id.verify()
    image.delete()
    return {
        "before": [before.valid, before.ready],
        "after": after.ready,
        "listed": listed,
        "reused": reused.ready,
        "deleted": not by_id.verify().valid,
    }


@app.function(**SMALL)
def broken_image() -> dict[str, bool]:
    image = lazycloud.Image(python_version="3.12", commands=["echo no such tool >&2; exit 9"])
    try:
        image.build()
    except lazycloud.ImageBuildError as error:
        return {"built": False, "why": bool(error.reason)}
    return {"built": True, "why": False}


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
