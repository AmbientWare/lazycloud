from __future__ import annotations

import json
import time
import uuid
from collections.abc import Iterator
from pathlib import Path
from typing import Any

import httpx
import pytest

from tests.live import ENDPOINT, TOKEN, WORKSPACE, eventually
from tests.project import deploy_project

pytestmark = pytest.mark.usefixtures("live", "isolated_imports")

TEAM = f"/v1/workspaces/{WORKSPACE}"
APP = """\
import time

import lazycloud

app = lazycloud.App("{app}")


@app.function(keep_warm=120, timeout_seconds=120)
def burn(seconds: float) -> int:
    spins = 0
    end = time.monotonic() + seconds
    while time.monotonic() < end:
        spins += 1
    return spins
"""


@pytest.fixture
def api() -> Iterator[httpx.Client]:
    with httpx.Client(
        base_url=ENDPOINT, headers={"Authorization": f"Bearer {TOKEN}"}, timeout=60
    ) as client:
        yield client


def changes(api: httpx.Client, **headers: str) -> Any:
    return api.stream("GET", f"{TEAM}/changes/stream", headers=headers)


def statuses(stream: httpx.Response, task_id: str) -> dict[str, str]:
    """Each status the stream told of the task until it succeeded, with its event's id."""
    assert stream.status_code == 200, stream.read()
    told: dict[str, str] = {}
    event = ""
    deadline = time.monotonic() + 60
    for line in stream.iter_lines():
        if line.startswith("id: "):
            event = line.removeprefix("id: ")
        elif line.startswith("data: "):
            for change in json.loads(line.removeprefix("data: ")).get("changes", []):
                if change.get("task_id") == task_id:
                    told.setdefault(change["status"], event)
        if "succeeded" in told or time.monotonic() > deadline:
            break
    return told


def test_a_task_on_a_host_is_seen_as_it_changes_with_its_containers_start_and_its_cpu(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, api: httpx.Client
) -> None:
    module = deploy_project(tmp_path, monkeypatch, APP.format(app=f"ob{uuid.uuid4().hex[:10]}"))

    with changes(api) as stream:
        call = module.burn.spawn(8)
        assert call.get(timeout_seconds=600) > 0
        told = statuses(stream, call.task_id)
    assert told.keys() >= {"queued", "running", "succeeded"}
    with changes(api, **{"Last-Event-ID": told["queued"]}) as resumed:
        assert statuses(resumed, call.task_id).keys() >= {"running", "succeeded"}

    graph = api.get(f"{TEAM}/tasks/{call.task_id}/call-graph").raise_for_status().json()
    container = graph["nodes"][0]["container_id"]
    lifecycles = api.post(f"{TEAM}/containers/lifecycles", json={"container_ids": [container]})
    (lifecycle,) = lifecycles.raise_for_status().json()["lifecycles"]
    stages = [stage["stage"] for stage in lifecycle["stages"]]
    assert stages[:5] == ["placement", "image", "source", "create", "runtime"]

    def measured() -> bool:
        metrics = api.get(f"{TEAM}/containers/{container}/metrics").raise_for_status().json()
        return any(p["cpu_millicores"] > 0 and p["memory_rss_bytes"] > 0 for p in metrics["points"])

    eventually(measured, seconds=120)
