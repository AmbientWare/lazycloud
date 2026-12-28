"""What the conformance app does from outside a container, one part per run."""

from __future__ import annotations

import json
import os
import sys
import tempfile
import zipfile
from collections.abc import Callable
from datetime import datetime
from functools import partial
from pathlib import Path
from typing import Any
from uuid import uuid4

import lazycloud
from app import (
    add,
    closing,
    edition,
    endings,
    greet,
    held,
    refusal,
    released,
    scratch,
    search,
    site,
    spare,
    speak,
    step,
    wait_forever,
)


def refused(kind: type[Exception], action: Callable[[], object]) -> bool:
    try:
        action()
    except kind:
        return True
    return False


def calls() -> dict[str, Any]:
    speak.remote("home")
    with lazycloud.remote_output(enabled=False):
        return {
            "local": lazycloud.is_local(),
            "remote": add.remote(20, b=22),
            "mapped": list(add.map([(1, 1), (2, 2)])),
        }


def release() -> dict[str, Any]:
    with lazycloud.remote_output(enabled=False):
        prepared = step.prepare()
        plan = released.plan()
        deployed = released.deploy()
    return {
        "prepared": bool(prepared),
        "plan": [[item.name, item.action.value] for item in plan.items],
        "deployed": [item.name for item in deployed.releases],
        "version": lazycloud.Workloads("conformance_release").get("add").version,
    }


def lacking() -> dict[str, Any]:
    (item,) = released.plan().items
    return {
        "planned": [refusal.gate.value for refusal in item.refusals or ()],
        "refused": refused(lazycloud.DeploymentRefusedError, released.deploy),
    }


def versions() -> dict[str, Any]:
    workloads = lazycloud.Workloads("conformance")
    get = workloads.get
    first = get("spare")
    with lazycloud.remote_output(enabled=False):
        spare.deploy()
    second = get("spare")
    one = workloads.submit("spare-v1").info()
    seen: dict[str, Any] = {
        "got": [first.name, first.kind.value, first.version],
        "by_id": lazycloud.Workloads().get(first.id).name,
        "deployed": [second.version, get("spare-v1").version],
        "called": [one.version, one.release_id == first.release_id],
        "unknown": [
            refused(lazycloud.WorkloadNotFoundError, lambda: get("spare-v9")),
            refused(lazycloud.WorkloadNotFoundError, lambda: get("nobody")),
            refused(lazycloud.WorkloadNotFoundError, lambda: workloads.submit("spare-v9")),
        ],
        "in_two_apps": refused(
            lazycloud.AmbiguousWorkloadError, lambda: lazycloud.Workloads().get("add")
        ),
        "one_version": [
            refusal(lambda: workloads.stop("spare-v1")),
            refusal(lambda: workloads.delete("spare-v1")),
            refusal(lambda: workloads.delete("spare-v2")),
        ],
        "unchanged": [get("spare").state.value, get("spare").version],
        "stopped": workloads.stop("spare-v2").state.value,
        "started": [workloads.start("spare-v1").state.value, get("spare").version],
    }
    workloads.delete("spare")
    left = [item.name for item in workloads.list()]
    return {**seen, "left": ["add" in left, "spare" in left]}


def cancelled() -> dict[str, Any]:
    with lazycloud.remote_output(enabled=False):
        call = wait_forever.spawn()
    call.cancel()
    result = call.wait()
    return {
        "ok": result.error is None,
        "says_so": "cancelled" in str(result.error),
        "requested_with": refusal(lambda: search.request(tags=[], untyped=[call])),
    }


def forever() -> None:
    wait_forever.remote()


def crowd() -> list[None]:
    return list(wait_forever.map([(), ()]))


def stopped() -> int | None:
    container = closing.request().body.decode()
    with lazycloud.remote_output(enabled=False):
        lazycloud.Container(container).attach()
    return endings.get(container)


def previewed() -> str:
    return greet.request(name="eve").body.decode()


def unsure() -> dict[str, Any]:
    failed = refusal(lambda: add.spawn(1, 1))
    ran = add.spawn(1, 1).cancel().release_id
    return {"failed": failed, "next": str(ran) == os.environ["CONFORMANCE_PREVIEW"]}


def synced(container: str, directory: str) -> bool:
    try:
        lazycloud.Container(container).attach(sync_dir=directory)
    except lazycloud.SdkError:
        return False
    return True


def requests() -> dict[str, Any]:
    answer = greet.request(name="ada", times=2)
    with lazycloud.remote_output(enabled=False):
        (deployed,) = edition.deploy().releases
    latest = edition.target("deployed", version=deployed.version).request()
    first = edition.target("deployed", version=1).request()
    page = site.request(method="GET", path="/about")
    return {
        "endpoint": [answer.status_code, answer.body.decode()],
        "versions": [latest.body.decode(), first.body.decode()],
        "web": [page.status_code, page.body.decode()],
    }


def secrets() -> dict[str, Any]:
    secret = lazycloud.Secret("LAPTOP_SECRET")
    secret.create("one")
    repeated = refusal(lambda: secret.create("again"))
    created = secret.get()
    secret.update("two")
    updated = secret.get()
    secret.set("three")
    replaced = secret.get()
    secret.delete()
    return {
        "values": [created, updated, replaced],
        "repeated": repeated,
        "deleted": refusal(secret.get),
    }


def scaling() -> dict[str, Any]:
    paused = held.stop().state.value
    resumed = held.start().state.value
    scaled = held.scale(2).scaling
    held.delete()
    names = [item.name for item in lazycloud.Workloads("conformance").list()]
    return {
        "paused": paused,
        "resumed": resumed,
        "scaled": scaled.min_containers if scaled is not None else None,
        "deleted": "held" not in names,
    }


def sandboxes() -> dict[str, Any]:
    box = scratch.create()
    try:
        blocked = box.set_network(block_network=True).block_network
        opened = box.set_network().block_network
        box.set_keep_warm(600)
        idle = [refusal(partial(box.set_keep_warm, seconds)) for seconds in (0, -5)]
        listed = [item.id for item in lazycloud.sandboxes("conformance")]
        return {
            "blocked": [blocked, opened, box.network().block_network],
            "listed": box.id in listed,
            "idle": idle,
            "counted": lazycloud.get_sandbox_stats("conformance").concurrent >= 1,
        }
    finally:
        box.stop()


def snapshots() -> dict[str, Any]:
    box = scratch.create()
    try:
        box.files.write("kept.txt", b"kept")
        snapshot = box.snapshot()
        # Saving an image takes as long as it is large.
        box.run("rm -rf /opt/runtime-python")
        saved = box.create_image()
    finally:
        box.stop()
    image = lazycloud.Image(saved)
    copy = lazycloud.App("conformance").sandbox(name="copy", image=image).create()
    try:
        copied = copy.files.read("kept.txt").decode()
    finally:
        copy.stop()
    restored = scratch.create_from_snapshot(snapshot)
    try:
        return {
            "image": copied,
            "snapshot": restored.files.read("kept.txt").decode(),
            "new": restored.id != box.id,
        }
    finally:
        restored.stop()
        lazycloud.delete_snapshot(snapshot)


SAVED = 1580702706


def artifacts() -> dict[str, Any]:
    folder = Path(tempfile.mkdtemp()) / "plots"
    (folder / "sub").mkdir(parents=True)
    script, elsewhere = folder / "sub" / "run.sh", folder.with_name("weights")
    for file, content in ((script, "echo"), (elsewhere, "heavy")):
        file.write_text(content)
        file.chmod(0o700)
        os.utime(file, (SAVED, SAVED))
    for name, target in (("latest", "sub/run.sh"), ("model", elsewhere), ("gone", "removed")):
        (folder / name).symlink_to(target)
    artifact = lazycloud.Artifact(folder)
    saved = artifact.save()
    assert saved.path is not None
    with zipfile.ZipFile(saved.path) as packed:
        members: dict[str, Any] = {
            item.filename: [
                packed.read(item).decode(),
                item.external_attr >> 16 & 0o777,
                datetime(*item.date_time).timestamp() == SAVED,
            ]
            for item in packed.infolist()
        }
    return {
        "name": saved.path.name,
        "members": members,
        "id": saved.id,
        "public": not refused(Exception, saved.public_url),
    }


def docker(sandbox: str) -> list[str]:
    box = lazycloud.connect_sandbox(sandbox)
    docker = box.docker
    docker.images()
    docker.run(
        "nginx",
        ["serve", "a b"],
        name="web",
        detach=True,
        remove=True,
        ports={"127.0.0.1:53": "53/udp", "8080": "80"},
        env={"A": "x=1", "B": "2"},
        volumes={"/data": "/d:ro"},
        cwd="/srv",
    )
    docker.run("nginx")
    docker.build("app", "web", dockerfile="web/Dockerfile", build_args={"V": "1"})
    docker.build("app")
    docker.pull("nginx")
    docker.push("nginx")
    docker.tag("a", "b")
    docker.ps()
    docker.ps(all=True)
    docker.logs("web")
    docker.exec("web", "ls", "-l")
    docker.stop("a", "b")
    docker.rm("a", "b", force=True)
    docker.rmi("a")
    docker.volume_create("v")
    docker.volume_ls()
    docker.volume_rm("v", "w")
    stack, elsewhere = docker.compose(), docker.compose("dev.yml", cwd="/srv")
    stack.up()
    services = stack.services()
    elsewhere.up(attach=True, build=True)
    elsewhere.services()
    stack.down(volumes=True, remove_orphans=True)
    stack.logs("web", tail=0)
    elsewhere.follow_logs()
    stack.ps()
    stack.build(no_cache=True, pull=True)
    box.run_code("print(1)", cwd="/srv", env={"A": "1"})
    return services


def refusals(sandbox: str, stopped: str) -> dict[str, Any]:
    box = lazycloud.connect_sandbox(sandbox)
    ran = box.start(["true"])
    ended = [ran.wait().exit_code, ran.info().exit_code, ran.wait().exit_code]
    large = Path(tempfile.mkdtemp()) / "model.pt"
    with large.open("wb") as file:
        file.truncate((64 << 20) + 1)
    uploading = partial(box.files.upload, large, "models/model.pt")
    downloading = partial(box.files.read, "models/model.pt")
    connecting = partial(lazycloud.connect_sandbox, stopped)
    return {
        "ended": ended,
        "refused": [refusal(uploading), refusal(downloading)],
        "said": [said(act) for act in (uploading, downloading, box.docker.images, connecting)],
    }


def saves(sandbox: str) -> dict[str, Any]:
    box = lazycloud.connect_sandbox(sandbox)
    saved = [box.snapshot(), box.create_image()]
    failing = (box.snapshot, box.create_image)
    return {
        "saved": saved,
        "refused": [refusal(act) for act in failing],
        "said": [said(act) for act in failing],
    }


def said(action: Callable[[], object]) -> str:
    try:
        action()
    except lazycloud.SdkError as error:
        return str(error)
    return ""


def images() -> dict[str, Any]:
    built, why = True, ""
    try:
        lazycloud.Image(base="not a reference").build()
    except lazycloud.ImageBuildError as error:
        built, why = False, error.reason
    unknown = False
    try:
        lazycloud.Image("img_" + "0" * 24).build()
    except lazycloud.ImageBuildError:
        unknown = True
    return {
        "with_files": lazycloud.Image(include=["app.*"]).verify().valid,
        "outside": refusal(lazycloud.Image(include=["../python/*"]).verify),
        "built": built,
        "why": bool(why),
        "unknown": unknown,
    }


def context() -> bool:
    folder = Path(tempfile.mkdtemp())
    (folder / "notes").mkdir()
    for name, content in {
        "Dockerfile": "FROM busybox\nCOPY . /files\n",
        "run.sh": "echo again\n" * 1000,
        "notes/a.txt": "alpha",
        "notes/ü.txt": "umlaut",
        "notes-1.txt": "",
    }.items():
        (folder / name).write_text(content)
        (folder / name).chmod(0o644)
    (folder / "run.sh").chmod(0o755)
    return lazycloud.Image(dockerfile=folder / "Dockerfile").verify().valid


def disks() -> dict[str, Any]:
    disk = lazycloud.Disk("laptop-disk")
    listed = [item.name for item in lazycloud.disks()]
    disk.delete()
    left = [item.name for item in lazycloud.disks()]
    return {"listed": listed, "left": left, "again": refusal(disk.delete)}


def volumes() -> list[list[str]]:
    made = [lazycloud.Volume(f"laptop-files-{n}") for n in (1, 2)]
    for volume in made:
        volume.create()

    def listed() -> list[str]:
        names = {volume.name for volume in made}
        return sorted(item.name for item in lazycloud.volumes() if item.name in names)

    created = listed()
    for volume in made:
        volume.delete()
    return [created, listed()]


def databases() -> dict[str, Any]:
    orders = lazycloud.Postgres("laptop-orders", disk="20Gi")
    unknown = refused(lazycloud.DatabaseNotFoundError, orders.info)
    made = orders.create()
    assert made.disk is not None
    orders.create_credential("reader", "read_only")

    def credentials() -> list[list[str]]:
        return [[item.name, item.access.value] for item in orders.credentials()]

    shared = credentials()
    rotated = orders.rotate_credential("reader").credential.name
    orders.delete_credential("reader")
    nothing = str(uuid4())
    seen: dict[str, Any] = {
        "available": lazycloud.get_database_options().available,
        "unknown": unknown,
        "made": [made.engine.value, made.status.phase.value, made.disk.size_gib],
        "again": orders.create().id == made.id,
        "engine": refusal(lazycloud.Valkey("laptop-orders").info),
        "listed": made.id in [item.id for item in lazycloud.databases()],
        "credentials": [shared, rotated, credentials()],
        "logged": len(list(orders.logs())),
        "backups": [
            refusal(orders.backup),
            len(list(orders.backups())),
            refusal(lambda: lazycloud.Postgres("copy").restore(nothing)),
            refusal(lambda: lazycloud.delete_database_backup(nothing)),
        ],
        "stopped": [
            orders.stop().status.phase.value in ("stopping", "stopped"),
            refused(lazycloud.DatabaseNotReadyError, orders.wait),
        ],
        "started": orders.start().status.phase.value,
    }
    grown = orders.update(disk="30Gi").disk
    seen["grown"] = grown.target_gib if grown is not None else None
    orders.delete(final_backup=False)
    return {**seen, "deleted": refused(lazycloud.DatabaseNotFoundError, orders.info)}


PARTS: list[Callable[..., Any]] = [
    calls,
    release,
    lacking,
    versions,
    cancelled,
    forever,
    crowd,
    stopped,
    previewed,
    unsure,
    synced,
    requests,
    secrets,
    scaling,
    sandboxes,
    snapshots,
    artifacts,
    docker,
    refusals,
    saves,
    images,
    context,
    disks,
    volumes,
    databases,
]

if __name__ == "__main__":
    print(json.dumps({part.__name__: part for part in PARTS}[sys.argv[1]](*sys.argv[2:])))
