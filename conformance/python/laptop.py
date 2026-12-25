"""What the conformance app does from outside a container, one part per run."""

from __future__ import annotations

import json
import sys
from collections.abc import Callable
from typing import Any

from lazycloud.session.deployment import DeploymentClient

import lazycloud
from app import add, greet, held, scratch, site, speak


def calls() -> dict[str, Any]:
    with lazycloud.output(enabled=False):
        return {
            "local": lazycloud.env.is_local(),
            "remote": add.remote(20, b=22),
            "spoken": speak.spawn("home").result(wait=True).ok,
        }


def requests() -> dict[str, Any]:
    answer = greet.request(name="ada", times=2)
    first = greet.target("deployed", deployment_version=1).request()
    page = site.request(method="GET", path="/about")
    return {
        "endpoint": [answer.status_code, answer.text],
        "version": [first.status_code, first.text],
        "web": [page.status_code, page.text],
    }


def secrets() -> dict[str, Any]:
    secret = lazycloud.Secret("LAPTOP_SECRET")
    secret.create("one")
    try:
        secret.create("again")
        repeated = "allowed"
    except RuntimeError:
        repeated = "refused"
    created = secret.get()
    updated = secret.update("two").value
    replaced = secret.set("three").value
    return {
        "values": [created, updated, replaced],
        "repeated": repeated,
        "deleted": secret.delete(),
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


def disks() -> list[str]:
    return [disk.name for disk in lazycloud.Disk.list()]


PARTS: list[Callable[[], Any]] = [calls, requests, secrets, scaling, sandboxes, disks]

if __name__ == "__main__":
    print(json.dumps({part.__name__: part for part in PARTS}[sys.argv[1]]()))
