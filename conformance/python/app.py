"""The workloads every language's conformance app has, written in Python."""

from __future__ import annotations

import os
import sys
import threading
import urllib.request
from dataclasses import dataclass, field
from datetime import datetime
from pathlib import Path
from typing import Any
from uuid import uuid4

from lazycloud._shared.lifecycle import LifecycleStartupContext, LifecycleTaskContext
from lazycloud.abstractions.volume import CompletedPart, PresignedUrlMethod
from lazycloud.clients.api import ApiError
from lazycloud.exceptions import RemoteTaskError
from lazycloud.session.deployment import DeploymentClient

import lazycloud

app = lazycloud.App("conformance")

IMAGE = lazycloud.Image(python_version="3.12")
SMALL: dict[str, Any] = {"image": IMAGE, "cpu": 0.125, "memory": "256Mi", "keep_warm": 1}
ONCE: dict[str, Any] = {**SMALL, "retries": 0}
VOLUME = lazycloud.Volume("conformance", mount_path="/data")


# Calls


@app.function(**SMALL)
def add(a: int, b: int = 2) -> int:
    return a + b


@app.function(**SMALL)
def defaults(required: int, valued: int = 3, nulled: int | None = None) -> list[int | None]:
    return [required, valued, nulled]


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


@dataclass
class Receipt:
    order: str
    total: float
    placed_at: datetime
    tags: dict[str, str]
    note: str | None = None


@app.function(**SMALL)
def receipt(order: Order) -> Receipt:
    total = sum(line.quantity * line.price for line in order.lines)
    return Receipt(order.id, total, order.placed_at, order.tags, order.note)


@app.function(**SMALL)
def speak(text: str) -> None:
    print(f"said {text}")
    print(f"warned {text}", file=sys.stderr)


@app.function(**ONCE)
def fail(message: str) -> None:
    print("about to fail")
    raise ValueError(message)


@app.function(**ONCE)
def pick(index: int) -> int:
    return [10, 20, 30][index]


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


# Hooks and retries

started: list[LifecycleStartupContext] = []
attempts: dict[str, int] = {}


def on_start(context: LifecycleStartupContext) -> None:
    started.append(context)


def report(context: LifecycleTaskContext) -> None:
    attempts[context.task_id] = context.attempt_number
    known = all((context.workspace_name, context.container_id, context.container_hostname))
    own = context.root_task_id == context.task_id and not context.parent_task_id
    print(
        f"{context.hook.value} {context.attempt_number}/{context.max_attempts}"
        f" error={context.error_message or 'none'} retrying={str(context.retry_scheduled).lower()}"
        f" own={str(own).lower()} known={str(known).lower()}"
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


@app.function(**SMALL, on_success=broken_hook)
def hooked() -> str:
    return "unharmed"


@app.function(**SMALL, on_start=on_start)
def prepared() -> dict[str, bool]:
    (context,) = started
    return {
        "workspace": bool(context.workspace_name),
        "container": bool(context.container_id),
        "hostname": bool(context.container_hostname),
        "handler": bool(context.handler),
    }


# HTTP


GREETING = "hello"


@app.endpoint(**ONCE, name="greet", methods=["GET", "POST"])
def greet(name: str = "you", times: int = 1) -> str:
    print(f"greeting {name}")
    if times < 1:
        raise ValueError("times must be positive")
    return " ".join([f"{GREETING} {name}"] * times)


@app.endpoint(**ONCE, name="price", route="/price")
def price(order: Order) -> dict[str, float]:
    return {"total": sum(line.quantity * line.price for line in order.lines)}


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
        case "GET", "/events":
            headers = [(b"content-type", b"text/event-stream")]
            await send({"type": "http.response.start", "status": 200, "headers": headers})
            await send({"type": "http.response.body", "body": b"data: 0\n\n", "more_body": True})
            await receive()
        case _:
            await _respond(send, 404, b"no such page", "text/plain")


site = app.asgi(name="site", image=IMAGE, cpu=0.125, memory="256Mi", concurrent_requests=8)(_site)


@app.realtime(name="chat", image=IMAGE, cpu=0.125, memory="256Mi", concurrent_requests=8)
def chat(message: str) -> Any:
    if message == "count":
        return (f"{n}" for n in range(3))
    if message == "object":
        return {"heard": message}
    return f"heard {message}"


# Calls between functions


@app.function(**SMALL)
def lineage() -> dict[str, bool]:
    child = parentage.spawn()
    seen = child.get()
    client = DeploymentClient()
    submitted: Any = client.submit(client.get("parentage", app="conformance")).result(wait=True)
    return {
        "root": seen["root"] == lazycloud.current_task_id(),
        "task": seen["task"] == child.task_id,
        "submitted": submitted["root"] == lazycloud.current_task_id(),
    }


@app.function(**SMALL)
def parentage() -> dict[str, str]:
    return {"task": lazycloud.current_task_id(), "root": lazycloud.current_root_task_id()}


@app.function(**SMALL)
def calls() -> dict[str, Any]:
    spawned = add.spawn(1, 1)
    first = spawned.get()
    chained = add.spawn(spawned, b=add.spawn(3, 4))
    again = spawned.rerun()
    reached = lazycloud.Task.from_id(spawned.task_id)
    broken = fail.spawn("deliberate")
    try:
        broken.get()
        raised = ""
    except RemoteTaskError as exc:
        raised = exc.message
    return {
        "remote": add.remote(20, b=22),
        "local": add.local(2, 3),
        "spawned": first,
        "chained": chained.get(),
        "mapped": list(add.map([(1, 1), (2, 2), 3])),
        "spawn_mapped": lazycloud.FunctionCall.gather(*add.spawn_map([(4, 4), 5])),
        "rerun": [again.get(), again.task_id != spawned.task_id],
        "from_id": reached.get().status.value,
        "finished": spawned.result().ok,
        "failed": [broken.result().status.value, raised],
        "output": broken.output(),
        "logs": [f"{entry.stream.value}: {entry.data}" for entry in broken.logs()][:1],
    }


@app.function(**SMALL)
def cancelling() -> str:
    call = wait_forever.spawn()
    call.cancel()
    return call.result(wait=True).status.value


@app.function(**SMALL)
def wait_forever() -> None:
    threading.Event().wait()


@app.function(**SMALL)
def watching() -> bool:
    seen: list[str] = []
    with lazycloud.progress(lambda task_id, pending: seen.append(task_id)):
        call = woken.spawn()
        call.get()
    return call.task_id in seen


@app.function(**SMALL)
def woken() -> None:
    return None


@app.function(**SMALL)
def call_out(target: str, name: str, a: int, b: int) -> object:
    client = DeploymentClient()
    return client.submit(client.get(name, app=target), a, kwargs={"b": b}).result(wait=True)


@app.function(**SMALL, cron="@yearly")
def tick(name: str = "clock") -> str:
    return f"{name} ticked"


# Stored values and files


@app.function(**SMALL)
def queues() -> dict[str, Any]:
    queue = lazycloud.Queue("conformance/jobs one")
    before: list[Any] = [queue.pop(), queue.peek(), queue.empty(), len(queue)]
    queue.put({"kind": "train", "shape": [1, 2]})
    queue.put(["deploy", 7])
    queue.put(None)
    held: list[Any] = [len(queue), queue.empty(), queue.peek()]
    taken: list[Any] = [queue.pop(), queue.pop(), queue.pop()]
    queue.put("left over")
    queue.delete()
    return {"before": before, "held": held, "taken": taken, "deleted": len(queue)}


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
    values.delete()
    return {"read": read, "held": held, "items": items, "deleted": len(values)}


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
    try:
        volume.stat("notes/a.txt")
        missing = ""
    except ApiError as exc:
        missing = exc.code.value if exc.code else ""
    copy = volume.get("moved/a.txt", f"/tmp/{uuid4()}/a.txt")
    tree = Path("/tmp") / str(uuid4())
    (tree / "sub").mkdir(parents=True)
    (tree / "one.txt").write_text("1")
    (tree / "sub" / "two.txt").write_text("2")
    volume.put(tree, "tree")
    seen: dict[str, Any] = {
        "listed": listed,
        "root": volume.list(),
        "read": [volume.read_text("moved/a.txt"), list(volume.read_bytes("notes/b.bin"))],
        "missing": missing,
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
    }
    artifact.delete()
    return {**seen, "deleted": not artifact.exists()}


@app.function(**SMALL, secrets=["CONFORMANCE_SECRET"])
def secrets() -> dict[str, bool]:
    value = os.environ["CONFORMANCE_SECRET"]
    print(f"the secret is {value}")
    return {"same": lazycloud.Secret("CONFORMANCE_SECRET").get() == value}


# Containers and images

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
        box.fs.delete_directory("data")
        left = [item.name for item in box.fs.list_files(".")]
        url = box.expose_port(8000)
        return {
            "ran": [ran.stdout, ran.stderr, ran.exit_code],
            "killed": [listed, sleeper.wait()],
            "entries": entries,
            "size": size,
            "found": [len(item.matches) for item in found],
            "replaced": local.read_text(),
            "deleted": "data" not in left,
            "urls": box.list_urls() == {8000: url},
            "connected": scratch.connect(box.container_id).run("echo again").stdout,
        }
    finally:
        box.terminate()


@app.function(**SMALL)
def images() -> dict[str, Any]:
    # Its own image: the platforms under test share a registry.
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


@app.function(cpu=0.125, memory="256Mi", keep_warm=1)
def default_image() -> dict[str, bool]:
    certificates = Path("/etc/ssl/certs/ca-certificates.crt")
    return {"linux": sys.platform == "linux", "certificates": certificates.exists()}


# Deployments


@app.endpoint(**ONCE, name="spare", route="/spare")
def spare() -> str:
    return "spare"


@app.function(**SMALL)
def deployments() -> dict[str, Any]:
    client = DeploymentClient()
    spare_one = client.get("spare", app="conformance")
    stopped = client.stop("spare", app="conformance")
    begun = client.start("spare", app="conformance")
    client.delete("spare", app="conformance")
    return {
        "listed": "add" in [item.name for item in client.list(app="conformance")],
        "got": [spare_one.name, spare_one.kind.value, spare_one.version],
        "stopped": stopped.state.value,
        "started": begun.state.value,
        "deleted": "spare" not in [item.name for item in client.list(app="conformance")],
    }
