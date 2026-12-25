"""One workload for every option an app can set. Nothing here ever runs."""

from __future__ import annotations

from dataclasses import dataclass, field
from datetime import datetime
from typing import Any, Literal

from lazycloud._shared.tasks import TaskStatus

import lazycloud
from lazycloud import schema

app = lazycloud.App("conformance_options")


def hook(context: Any) -> None:
    del context


def other_hook(context: Any) -> None:
    del context


@app.function
def plain() -> None: ...


@app.function(
    cpu=(0.5, 2),
    memory=("512Mi", "1Gi"),
    disk="20Gi",
    gpu=["T4", "any"],
    gpu_count=2,
    preemptible=False,
    region="us-east",
    availability_zone="us-east-1a",
    env={"MODE": "test"},
    secrets=["TOKEN"],
    metadata={"team": "platform", "tier": 1},
)
def resourced() -> None: ...


@app.function(
    timeout_seconds=90,
    concurrency=4,
    in_process=True,
    keep_warm=0,
    max_pending_tasks=50,
    autoscaler=lazycloud.Autoscaler(min_containers=1, max_containers=5, tasks_per_container=2),
    retries=4,
    retry_policy=lazycloud.RetryPolicy(
        max_attempts=2,
        delay_seconds=1.5,
        backoff=lazycloud.RetryBackoff.Exponential,
        max_delay_seconds=30,
        retry_on_statuses=(TaskStatus.Timeout,),
    ),
    callback_url="https://example.com/done",
    authorized=False,
)
def queued() -> None: ...


@app.function(cron="every 5m", retries=2, retry_delay_seconds=3)
def scheduled(day: str = "today") -> str:
    return day


@app.function(cron="@daily", retries=0, task_policy=lazycloud.TaskPolicy(timeout_seconds=60))
def daily() -> None: ...


@app.function(
    on_start=[hook, other_hook],
    on_running=hook,
    on_success=hook,
    on_error=hook,
    on_retry=hook,
    on_failure=hook,
    on_finish=[hook, other_hook],
)
def hooked() -> None: ...


@app.function(machine="lab")
def pinned() -> None: ...


@app.function(image=lazycloud.Image(architecture="arm64"))
def armed() -> None: ...


@app.function(docker_enabled=True, image=lazycloud.Image().with_docker())
def dockered() -> None: ...


@app.function(
    volumes=[
        lazycloud.Volume("shared"),
        lazycloud.Volume("models", mount_path="/models"),
        lazycloud.CloudBucket(
            "assets",
            "/assets",
            lazycloud.CloudBucketConfig(
                read_only=True,
                access_key="ASSETS_KEY",
                secret_key="ASSETS_SECRET",
                endpoint="https://objects.example.com",
                region="us-east-1",
                force_path_style=True,
                bucket="company-assets",
                prefix="public/",
            ),
        ),
    ],
)
def stored() -> None: ...


main = lazycloud.Postgres("main", size="medium", disk="50Gi", high_availability=True, public=True)
cache = lazycloud.Valkey("cache", cache=True)


@app.function(databases=[main, cache, main.credential("reports", access="read_only")])
def connected() -> None: ...


# Contracts


@dataclass
class Address:
    city: str
    zip: str | None = None


@dataclass
class Person:
    name: str
    age: int
    score: float
    active: bool
    born: datetime
    address: Address
    tags: list[str]
    limits: dict[str, int]
    previous: list[Address] = field(default_factory=list[Address])


@app.function
def typed(
    person: Person, level: Literal["low", "high"], count: int = 3, note: str | None = None
) -> list[Person]:
    del level, count, note
    return [person]


@app.function(
    inputs=schema.Schema(
        {
            "photo": schema.Image(max_size=(1024, 1024), allowed_formats=["PNG"], quality=90),
            "notes": schema.File(),
        }
    ),
    outputs=schema.Schema({"photo": schema.Image(), "words": schema.Integer()}),
)
def media(photo: Any, notes: Any) -> Any:
    del notes
    return {"photo": photo, "words": 1}


# HTTP


@app.endpoint(
    name="quote",
    route="/quote",
    domain="quotes.example.com",
    methods=["GET", "PUT"],
    timeout_seconds=30,
    workers=2,
    concurrency=8,
    keep_warm=60,
    max_pending_tasks=20,
    autoscaler=lazycloud.Autoscaler(max_containers=3, tasks_per_container=4),
    retries=1,
    retry_delay_seconds=2,
    callback_url="https://example.com/quoted",
    authorized=False,
    checkpoint_enabled=True,
    on_start=hook,
)
def quote(text: str) -> dict[str, str]:
    return {"text": text}


@app.endpoint(name="simple")
def simple() -> str:
    return "simple"


async def _pages(scope: Any, receive: Any, send: Any) -> None: ...


@app.realtime(name="talk")
def talk(message: str) -> str:
    return message


pages = app.asgi(
    name="pages",
    workers=2,
    concurrent_requests=16,
    keep_warm_seconds=30,
    max_pending_tasks=40,
    timeout_seconds=45,
    on_start=hook,
)(_pages)


# Containers

app.pod(name="bare")
app.pod(
    name="server",
    command=["serve", "--port", "8080"],
    ports={"http": 8080, "admin": 9090},
    keep_warm=120,
    disks=[lazycloud.Disk("state", size="20Gi", mount_path="/state")],
    authorized=True,
    checkpoint_enabled=True,
    checkpoint_readiness_path="/ready",
    checkpoint_readiness_port=9090,
    checkpoint_readiness_timeout_seconds=60,
    checkpoint_readiness_interval_seconds=2,
    health_check_path="/health",
    health_check_port=8080,
    allow_list=["10.0.0.0/8"],
)
app.pod(name="raw", ports={"game": 7777}, tcp=True, ssh=True, block_network=True)
app.devbox(
    "box",
    image=lazycloud.Image(base_image="debian:trixie"),
    disk="100Gi",
    memory="4Gi",
    agent_harnesses=[lazycloud.AgentHarness.Codex],
    command=["sleep", "infinity"],
    ports={"web": 3000},
    keep_warm=900,
    disks=[lazycloud.Disk("scratch", mount_path="/scratch")],
)


# Images


def image_pod(name: str, image: lazycloud.Image) -> None:
    app.pod(name=name, image=image, command=["true"])


image_pod("image_by_id", lazycloud.Image.from_id("img_0123456789abcdef01234567"))
image_pod(
    "image_from_registry",
    lazycloud.Image(
        base_image="registry.example.com/tools:1",
        base_image_creds={"REGISTRY_USERNAME": "robot", "REGISTRY_PASSWORD": "sesame"},
        architecture="arm64",
    )
    .add_commands(["install one", "install two"])
    .with_envs({"LANG": "C.UTF-8"})
    .with_secrets(["BUILD_TOKEN"])
    .build_with_gpu("T4"),
)
image_pod("image_from_dockerfile", lazycloud.Image.from_dockerfile("files/Dockerfile"))
image_pod("image_with_files", lazycloud.Image(base_image="debian:trixie").add_local_path("files/*"))
