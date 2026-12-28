"""What the conformance app does from outside a container, one part per run."""

from __future__ import annotations

import json
import os
import sys
import tempfile
import zipfile
from collections.abc import Callable
from datetime import datetime
from pathlib import Path
from typing import Any
from uuid import uuid4

from lazycloud.abstractions.database import DatabaseNotFoundError, DatabaseNotReadyError
from lazycloud.abstractions.pod import PodOperationError
from lazycloud.exceptions import AmbiguousDeploymentError, DeploymentNotFoundError
from lazycloud.session.deployment import DeploymentClient, DeploymentRefusedError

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
    with lazycloud.output(enabled=False):
        return {
            "local": lazycloud.env.is_local(),
            "remote": add.remote(20, b=22),
            "mapped": list(add.map([(1, 1), (2, 2)])),
        }


def release() -> dict[str, Any]:
    with lazycloud.output(enabled=False):
        prepared = step.prepare()
        plan = released.plan()
        deployed = released.deploy()
    return {
        "prepared": bool(prepared),
        "plan": [[item.name, item.action.value] for item in plan.items],
        "deployed": [item.name for item in deployed.releases],
        "version": DeploymentClient().get("add", app="conformance_release").version,
    }


def lacking() -> dict[str, Any]:
    (item,) = released.plan().items
    return {
        "planned": [refusal.gate.value for refusal in item.refusals or ()],
        "refused": refused(DeploymentRefusedError, released.deploy),
    }


def versions() -> dict[str, Any]:
    client = DeploymentClient()

    def get(reference: str) -> Any:
        return client.get(reference, app="conformance")

    first = get("spare")
    with lazycloud.output(enabled=False):
        spare.deploy()
    second = get("spare")
    one = client.submit(get("spare-v1")).task.get()
    seen: dict[str, Any] = {
        "got": [first.name, first.kind.value, first.version],
        "by_id": client.get(str(first.id)).name,
        "deployed": [second.version, get("spare-v1").version],
        "called": [one.version, one.release_id == first.release_id],
        "unknown": [
            refused(DeploymentNotFoundError, lambda: get("spare-v9")),
            refused(DeploymentNotFoundError, lambda: get("nobody")),
            refused(DeploymentNotFoundError, lambda: client.submit("spare-v9")),
        ],
        "in_two_apps": refused(AmbiguousDeploymentError, lambda: client.get("add")),
        "one_version": [
            refusal(lambda: client.stop("spare-v1")),
            refusal(lambda: client.delete("spare-v1")),
            refusal(lambda: client.delete("spare-v2")),
        ],
        "unchanged": [get("spare").state.value, get("spare").version],
        "stopped": client.stop("spare-v2").state.value,
        "started": [client.start("spare-v1").state.value, get("spare").version],
    }
    client.delete("spare")
    left = [item.name for item in client.list(app="conformance")]
    return {**seen, "left": ["add" in left, "spare" in left]}


def cancelled() -> dict[str, Any]:
    with lazycloud.output(enabled=False):
        call = wait_forever.spawn()
    call.cancel()
    result = call.result(wait=True)
    return {
        "ok": result.ok,
        "says_so": "cancelled" in str(result.error),
        "requested_with": refusal(lambda: search.request(tags=[], untyped=[call])),
    }


def forever() -> None:
    wait_forever.remote()


def crowd() -> list[None]:
    return list(wait_forever.map([(), ()]))


def stopped() -> int | None:
    container = closing.request().text
    lazycloud.Container(container).attach(hide_logs=True)
    return endings.get(container)


def previewed() -> str:
    return greet.request(name="eve").text


def unsure() -> dict[str, Any]:
    failed = refusal(lambda: add.spawn(1, 1))
    ran = add.spawn(1, 1).cancel().release_id
    return {"failed": failed, "next": str(ran) == os.environ["CONFORMANCE_PREVIEW"]}


def synced(container: str, directory: str) -> bool:
    try:
        lazycloud.Container(container).attach(sync_dir=directory)
    except PodOperationError:
        return False
    return True


def requests() -> dict[str, Any]:
    answer = greet.request(name="ada", times=2)
    with lazycloud.output(enabled=False):
        (deployed,) = edition.deploy().releases
    latest = edition.target("deployed", deployment_version=deployed.version).request()
    first = edition.target("deployed", deployment_version=1).request()
    page = site.request(method="GET", path="/about")
    return {
        "endpoint": [answer.status_code, answer.text],
        "versions": [latest.text, first.text],
        "web": [page.status_code, page.text],
    }


def secrets() -> dict[str, Any]:
    secret = lazycloud.Secret("LAPTOP_SECRET")
    secret.create("one")
    repeated = refusal(lambda: secret.create("again"))
    created = secret.get()
    updated = secret.update("two").value
    replaced = secret.set("three").value
    secret.delete()
    return {
        "values": [created, updated, replaced],
        "repeated": repeated,
        "deleted": refusal(secret.get),
    }


def scaling() -> dict[str, Any]:
    paused = held.pause().state.value
    resumed = held.resume().state.value
    scaled = held.scale(2).scaling
    held.delete()
    names = [item.name for item in DeploymentClient().list(app="conformance")]
    return {
        "paused": paused,
        "resumed": resumed,
        "scaled": scaled.min_containers if scaled is not None else None,
        "deleted": "held" not in names,
    }


def sandboxes() -> dict[str, Any]:
    box = scratch.create()
    try:
        blocked = box.update_network_permissions(block_network=True).block_network
        opened = box.update_network_permissions().block_network
        box.update_ttl(600)
        listed = [str(item.id) for item in scratch.list(app_id="conformance")]
        return {
            "blocked": [blocked, opened, box.network_permissions().block_network],
            "listed": box.container_id in listed,
            "counted": scratch.stats(app_id="conformance").concurrent >= 1,
        }
    finally:
        box.terminate()


def snapshots() -> dict[str, Any]:
    box = scratch.create()
    try:
        box.fs.write_bytes("kept.txt", b"kept")
        snapshot = box.snapshot_memory()
        # Saving an image takes as long as it is large.
        box.run("rm -rf /opt/runtime-python")
        saved = box.create_image_from_filesystem()
    finally:
        box.terminate()
    image = lazycloud.Image.from_id(saved)
    copy = lazycloud.App("conformance").sandbox(name="copy", image=image).create()
    try:
        copied = copy.fs.read_bytes("kept.txt").decode()
    finally:
        copy.terminate()
    restored = scratch.create_from_memory_snapshot(snapshot)
    try:
        return {
            "image": copied,
            "snapshot": restored.fs.read_bytes("kept.txt").decode(),
            "new": restored.container_id != box.container_id,
        }
    finally:
        restored.terminate()
        scratch.delete_memory_snapshot(snapshot)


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
    artifact = lazycloud.Artifact(path=folder)
    saved = artifact.save()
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
        "id": saved.artifact_id,
        "public": not refused(Exception, artifact.public_url),
    }


def docker(sandbox: str) -> list[str]:
    box = scratch.connect(sandbox)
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
    docker.exec("web", ["ls", "-l"])
    docker.stop("a", "b")
    docker.rm("a", "b", force=True)
    docker.rmi("a")
    docker.volume_create("v")
    docker.volume_ls()
    docker.volume_rm("v", "w")
    stack = docker.compose_up()
    docker.compose_up(file="dev.yml", detach=False, build=True, cwd="/srv")
    docker.compose_down(volumes=True, remove_orphans=True)
    docker.compose_logs(service="web", tail=0)
    docker.compose_logs(file="dev.yml", follow=True, cwd="/srv")
    docker.compose_ps()
    docker.compose_build(no_cache=True, pull=True)
    box.process.run_code("print(1)", cwd="/srv", env={"A": "1"})
    return stack.services


def images() -> dict[str, Any]:
    built = lazycloud.Image(base_image="not a reference").build()
    outside = lazycloud.Image().add_local_path("../python/*")
    return {
        "with_files": lazycloud.Image().add_local_path("app.*").verify().valid,
        "outside": refusal(outside.verify),
        "built": built.success,
        "why": bool(built.error),
    }


def disks() -> dict[str, Any]:
    disk = lazycloud.Disk("laptop-disk")
    listed = [item.name for item in lazycloud.Disk.list()]
    disk.delete()
    left = [item.name for item in lazycloud.Disk.list()]
    return {"listed": listed, "left": left, "again": refusal(disk.delete)}


def volumes() -> list[list[str]]:
    made = [lazycloud.Volume(f"laptop-files-{n}") for n in (1, 2)]
    for volume in made:
        volume.create()

    def listed() -> list[str]:
        names = {volume.name for volume in made}
        return sorted(item.name for item in lazycloud.Volume.list_all() if item.name in names)

    created = listed()
    for volume in made:
        volume.delete()
    return [created, listed()]


def databases() -> dict[str, Any]:
    orders = lazycloud.Postgres("laptop-orders", disk="20Gi")
    unknown = refused(DatabaseNotFoundError, orders.get)
    made = orders.create()
    assert made.volume is not None
    orders.create_credential("reader", "read_only")

    def credentials() -> list[list[str]]:
        return [[item.name, item.access.value] for item in orders.credentials()]

    shared = credentials()
    rotated = orders.rotate_credential("reader").credential.name
    orders.delete_credential("reader")
    nothing = uuid4()
    seen: dict[str, Any] = {
        "available": orders.options().available,
        "unknown": unknown,
        "made": [made.engine.value, made.status.phase.value, made.volume.size_gib],
        "again": orders.create().id == made.id,
        "engine": refusal(lazycloud.Valkey("laptop-orders").get),
        "listed": made.id in [item.id for item in lazycloud.Postgres.list()],
        "credentials": [shared, rotated, credentials()],
        "logged": len(list(orders.logs())),
        "backups": [
            refusal(orders.backup),
            len(orders.backups()),
            refusal(lambda: lazycloud.Postgres("copy").restore(nothing)),
            refusal(lambda: orders.delete_backup(nothing)),
        ],
        "stopped": [
            orders.stop().status.phase.value in ("stopping", "stopped"),
            refused(DatabaseNotReadyError, orders.wait),
        ],
        "started": orders.start().status.phase.value,
    }
    grown = orders.grow("30Gi").volume
    seen["grown"] = grown.target_gib if grown is not None else None
    orders.delete(final_backup=False)
    return {**seen, "deleted": refused(DatabaseNotFoundError, orders.get)}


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
    images,
    disks,
    volumes,
    databases,
]

if __name__ == "__main__":
    print(json.dumps({part.__name__: part for part in PARTS}[sys.argv[1]](*sys.argv[2:])))
