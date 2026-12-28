from __future__ import annotations

import os
from collections.abc import Callable
from typing import Any

import lazycloud
from lazycloud import schema

app = lazycloud.App("conformance_refused")
FILED = schema.Schema({"page": schema.File()})


def nothing() -> None: ...


def dated(day: str) -> str:
    return day


def function(**options: Any) -> Callable[[], object]:
    return lambda: app.function(**options)(nothing)


def twice() -> None:
    app.function(name="nothing")(nothing)
    app.function(name="nothing")(dated)


DEFINITIONS: dict[str, Callable[[], object]] = {
    "twice": twice,
    "name": function(name="two words"),
    "app_name": lambda: lazycloud.App("Two Words").function()(nothing),
    "cron_input": lambda: app.function(cron="@daily")(dated),
    "cron": function(cron="soon"),
    "endpoint_timeout": lambda: app.endpoint(name="nothing", timeout=86400)(nothing),
    "keep_warm": function(keep_warm=-1),
    "cpu": function(cpu=-1),
    "concurrency": function(concurrency=-1),
    "secret_name": function(secrets=["two words"]),
    "pod_port": lambda: app.pod("server", ports={"web": 99999}),
    "python_version": lambda: function(image=lazycloud.Image(python_version="3.10"))(),
    "file_answer": lambda: app.endpoint(name="filed", outputs=FILED)(nothing),
    "methods": lambda: app.endpoint(name="nothing", methods=["FETCH"])(nothing),
    "autoscaler": lambda: function(
        autoscaler=lazycloud.Autoscaler(min_containers=3, max_containers=2)
    )(),
    "memory": function(memory="lots"),
    "any_gpu": function(gpu=["any", "T4"]),
    "machine_region": function(machine="lab", region="us-east"),
    "callback": function(callback_url="ftp://example.com"),
    "timeout": function(timeout=-1),
    "retries": function(retries=-1),
    "database_name": lambda: function(databases=[lazycloud.Postgres("main-ro")])(),
    "cache_disk": lambda: function(databases=[lazycloud.Valkey("v", cache=True, disk="10Gi")])(),
    "bucket_keys": lambda: function(
        volumes=[lazycloud.CloudBucket("assets", "/assets", access_key="KEY", secret_key="")]
    )(),
    "volume_path": lambda: function(volumes=[lazycloud.Volume("assets", "assets")])(),
    "bucket_path": lambda: function(
        volumes=[lazycloud.CloudBucket("assets", "assets", access_key="KEY", secret_key="SECRET")]
    )(),
    "root_disk": lambda: app.pod("server", disks=[lazycloud.Disk("state", mount_path="/")]),
    "gpu_model": function(gpu="T5"),
    "pod_name": lambda: app.pod("two words"),
    "devbox_disk": lambda: app.devbox("box", root_disk="1Gi", memory="4Gi"),
    "devbox_agents": lambda: app.devbox(
        "box",
        root_disk="20Gi",
        memory="4Gi",
        image=lazycloud.Image("img_0123456789abcdef01234567"),
    ),
}

DEFINITIONS[os.environ["CONFORMANCE_REFUSED"]]()
