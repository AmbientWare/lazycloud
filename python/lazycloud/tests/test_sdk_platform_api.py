from __future__ import annotations

import base64
import hashlib
import io
import json
import pickle
import zipfile
from collections.abc import Iterator
from pathlib import Path
from typing import Any, cast

import pytest
from lazycloud._shared.function_payloads import cloudpickle_bytes
from lazycloud.cli.components.errors import ClientError
from lazycloud.cli.main import start
from lazycloud.clients.api import ApiError
from lazycloud.config import get_profile
from lazycloud.exceptions import (
    FunctionNotDeployedError,
    RemoteTaskError,
)
from lazycloud.session.deployment import DeploymentOperationError
from lazycloud.terminal import Terminal

from tests.api_server import (
    TOKEN,
    WORKSPACE,
    ApiRequest,
    FakeApi,
    Reply,
    StreamAborted,
    error_reply,
    json_reply,
    press_ctrl_c,
    serve_deployment,
)
from tests.cli import invoke_cli
from tests.project import import_project
from tests.records import (
    APP_ID,
    IMAGE_ID,
    NOW,
    RELEASE_ID,
    image_record,
    log_record,
    machine_record,
    record_id,
    task_record,
    workload_record,
)

pytestmark = pytest.mark.usefixtures("isolated_imports")

BUILD_ID = "0192f0a0-0000-7000-8000-0000000000b1"
FUNCTION = "/v1/workspaces/team/apps/reports/workloads/function/summarize_sales"
TASKS = f"{FUNCTION}/tasks"
RUN = f"{FUNCTION}/run"
WAIT = "/v1/workspaces/team/tasks/wait"
CANCEL = "/v1/workspaces/team/tasks/[^/]+/cancel"

REPORTS = """\
import lazycloud

app = lazycloud.App("reports")


@app.function(
    image=lazycloud.Image(python_version="3.11"),
    cpu=0.5,
    memory="1Gi",
    timeout_seconds=120,
    retries=2,
    retry_delay_seconds=1.5,
    concurrency=4,
    keep_warm=30,
    max_pending_tasks=50,
    autoscaler={"max_containers": 3, "tasks_per_container": 2},
    env={"MODE": "test"},
)
def summarize_sales(values: list[int]) -> int:
    return sum(values)
"""


def _pickled(value: object) -> str:
    return base64.b64encode(cloudpickle_bytes(value)).decode()


def _finished(task: dict[str, object], *value: object) -> dict[str, object]:
    entry: dict[str, object] = {"task": task, "result_omitted": False}
    if value:
        entry["result"] = {"encoding": "cloudpickle", "data": _pickled(value[0])}
    return entry


def _inputs(request: ApiRequest) -> list[dict[str, Any]]:
    body = request.json()
    decoded: list[dict[str, Any]] = []
    for item in body["inputs"]:
        assert item["encoding"] == "cloudpickle"
        decoded.append(pickle.loads(base64.b64decode(item["data"])))
    return decoded


def _events(*events: dict[str, object], dropped: bool = False) -> Reply:
    def lines() -> Iterator[bytes]:
        for event in events:
            yield json.dumps(event).encode() + b"\n"
        if dropped:
            raise StreamAborted

    return 200, {"Content-Type": "application/x-ndjson"}, lines()


def test_deploy_sends_the_spec_the_contract_defines_and_uploads_the_source_once_without_the_token(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi
) -> None:
    reports = import_project(tmp_path, monkeypatch, "reports", REPORTS)
    stored: set[str] = set()
    serve_deployment(fake_api, stored)

    deployment = reports.app.deploy()

    assert [release.name for release in deployment.releases] == ["summarize_sales"]
    (upload,) = fake_api.calls("PUT", "/upload/.*")
    sha = upload.path.rsplit("/", 1)[1]
    assert hashlib.sha256(upload.body).hexdigest() == sha
    assert upload.headers["x-amz-checksum-sha256"] == sha
    assert "authorization" not in upload.headers
    assert "reports.py" in zipfile.ZipFile(io.BytesIO(upload.body)).namelist()
    (request,) = fake_api.calls("POST", "/v1/workspaces/team/apps/reports/deployments")
    assert request.headers["authorization"] == f"Bearer {TOKEN}"
    body = request.json()
    contract = body["workloads"][0].pop("client_contract")
    assert contract["operation"]["parameters"][0]["name"] == "values"
    assert body == {
        "workloads": [
            {
                "kind": "function",
                "name": "summarize_sales",
                "runtime": "python",
                "handler": "reports:summarize_sales",
                "source": {"sha256": sha},
                "image": {"python_version": "3.11", "image_id": IMAGE_ID},
                "resources": {"cpu_millis": 500, "memory_mib": 1024},
                "retry_policy": {"max_attempts": 3, "delay_seconds": 1.5, "backoff": "fixed"},
                "concurrency": 4,
                "timeout_seconds": 120,
                "keep_warm_seconds": 30,
                "autoscaler": {"min_containers": 0, "max_containers": 3, "tasks_per_container": 2},
                "max_pending_tasks": 50,
                "environment": {"MODE": "test"},
            }
        ],
        "prune": False,
    }

    reports.summarize_sales.deploy()

    assert len(fake_api.calls("PUT", "/upload/.*")) == 1


RUNTIME_OPTIONS = """\
import lazycloud

app = lazycloud.App("reports")


def announce(ctx):
    print(ctx.hook)


@app.function(
    cron="Every 5m",
    secrets=["API_TOKEN", "DB_URL", "API_TOKEN"],
    callback_url=" https://hooks.example.com/tasks ",
    concurrency=4,
    in_process=True,
    keep_warm=-1,
    autoscaler={"min_containers": 1, "max_containers": 2},
    on_start=announce,
    on_retry=[announce, "reports:announce"],
    metadata={"team": "data"},
)
def nightly() -> None:
    pass
"""


RETRY_ON = """\
import lazycloud
from lazycloud._shared.tasks import RetryPolicy, TaskStatus

app = lazycloud.App("reports")


@app.function(
    retry_policy=RetryPolicy(
        max_attempts=3, delay_seconds=20, retry_on_statuses=(TaskStatus.Timeout,)
    )
)
def flaky() -> None:
    pass


@app.function(retry_policy=RetryPolicy(max_attempts=3, retry_on_statuses=(TaskStatus.Cancelled,)))
def never() -> None:
    pass


@app.endpoint(retry_policy=RetryPolicy(max_attempts=2, retry_on_statuses=(TaskStatus.Timeout,)))
def slow() -> None:
    pass
"""


STORAGE_OPTIONS = """\
import lazycloud

app = lazycloud.App("reports")


@app.function(
    disk="10Gi",
    volumes=[
        lazycloud.Volume("data"),
        lazycloud.CloudBucket(
            "models",
            "/models",
            lazycloud.CloudBucketConfig(
                bucket="user-models",
                prefix="v1",
                region="us-east-2",
                access_key="AWS_KEY",
                secret_key="AWS_SECRET",
                read_only=True,
            ),
        ),
    ],
)
def train() -> None:
    pass
"""


PLACEMENT_OPTIONS = """\
import lazycloud

app = lazycloud.App("reports")


@app.function(
    gpu=[lazycloud.GpuType.RTXPro6000, "nvidia-l40s", lazycloud.GpuType.Any],
    gpu_count=2,
    region="us-west",
    availability_zone="usw2-az1",
    preemptible=False,
)
def train() -> None:
    pass


@app.function(gpu="L4", machine="gpu-1")
def pinned() -> None:
    pass


@app.function()
def anywhere() -> None:
    pass
"""


HTTP_OPTIONS = """\
import lazycloud

app = lazycloud.App("reports")


@app.endpoint(name="api", route="/count", methods=["post"], workers=2, concurrency=8,
              authorized=False, callback_url=" https://hooks.example.com/requests ")
def api(text: str) -> dict:
    return {}


async def web(scope, receive, send): ...


service = app.asgi(name="service", concurrent_requests=4, keep_warm_seconds=60)(web)
"""

PODS = """\
import lazycloud

app = lazycloud.App("reports")

web = app.pod(
    name="web",
    command=["python", "-m", "http.server", "8080"],
    ports={"http": 8080},
    cpu=0.5,
    memory="256Mi",
    env={"MODE": "test"},
    keep_warm=-1,
    health_check_path="/health",
    ssh=True,
    allow_list=["10.0.0.0/8"],
    docker_enabled=True,
    preemptible=False,
    checkpoint_enabled=True,
    checkpoint_readiness_path="/ready",
    checkpoint_readiness_port=8080,
)

box = app.devbox(
    "box", image=lazycloud.Image(), disk="10Gi", cpu=2, memory="4Gi", agent_harnesses=[]
)

scratch = app.sandbox(name="scratch", ports=[8000], block_network=True)
"""

CUSTOM_TYPES = """\
from typing import NewType, TypeVar

import lazycloud

app = lazycloud.App("reports")


class Value:
    def __init__(self, number: int = 7) -> None:
        self.number = number


Wrapped = NewType("Wrapped", Value)
Generic = TypeVar("Generic", bound=Value)
DEFAULT = Value()


@app.function()
def echo(value: Value = DEFAULT, wrapped: Wrapped = DEFAULT, generic: Generic = DEFAULT) -> Value:
    return value
"""

ABSENT = object()


def _holds(spec: Any, expected: Any) -> bool:
    if not isinstance(expected, dict):
        return spec == expected
    if not isinstance(spec, dict):
        return False
    fragment = cast("dict[str, Any]", expected)
    fields = cast("dict[str, Any]", spec)
    return all(
        key not in fields if value is ABSENT else key in fields and _holds(fields[key], value)
        for key, value in fragment.items()
    )


SPEC_FIELDS: list[tuple[str, str, dict[str, Any]]] = [
    (
        "runtime",
        RUNTIME_OPTIONS,
        {
            "nightly": {
                "cron": "Every 5m",
                "secrets": ["API_TOKEN", "DB_URL"],
                "callback_url": "https://hooks.example.com/tasks",
                "in_process": True,
                "keep_warm_seconds": -1,
                "metadata": {"team": "data"},
                "lifecycle_hooks": {
                    "on_start": ["reports:announce"],
                    "on_retry": ["reports:announce", "reports:announce"],
                },
            }
        },
    ),
    (
        "retry",
        RETRY_ON,
        {
            "flaky": {
                "retry_policy": {
                    "max_attempts": 3,
                    "delay_seconds": 20,
                    "retry_on": ["timeout"],
                }
            },
            "never": {"retry_policy": {"max_attempts": 1, "retry_on": ABSENT}},
            "slow": {"retry_policy": {"max_attempts": 2, "retry_on": ["timeout"]}},
        },
    ),
    (
        "storage",
        STORAGE_OPTIONS,
        {
            "train": {
                "resources": {"disk_mib": 10 * 1024},
                "volumes": [
                    {"name": "data", "mount_path": "/volumes/data", "read_only": False},
                    {
                        "name": "models",
                        "mount_path": "/models",
                        "read_only": True,
                        "cloud_bucket": {
                            "bucket": "user-models",
                            "prefix": "v1/",
                            "region": "us-east-2",
                            "force_path_style": False,
                            "access_key_secret": "AWS_KEY",
                            "secret_key_secret": "AWS_SECRET",
                        },
                    },
                ],
            }
        },
    ),
    (
        "placement",
        PLACEMENT_OPTIONS,
        {
            "train": {
                "resources": {"gpu": ["RTXPro6000", "L40S", "any"], "gpu_count": 2},
                "placement": {
                    "region": "us-west",
                    "availability_zone": "usw2-az1",
                    "preemptible": False,
                },
            },
            "pinned": {
                "resources": {"gpu": ["L4"], "gpu_count": ABSENT},
                "placement": {"machine": "gpu-1"},
            },
            "anywhere": {"resources": {"gpu": ABSENT}, "placement": ABSENT},
        },
    ),
    (
        "http",
        HTTP_OPTIONS,
        {
            "api": {
                "kind": "endpoint",
                "handler": "reports:api",
                "http": {
                    "kind": "endpoint",
                    "route": "/count",
                    "methods": ["POST"],
                    "workers": 2,
                },
                "authorized": False,
                "callback_url": "https://hooks.example.com/requests",
                "concurrency": 8,
            },
            "service": {
                "kind": "asgi",
                "handler": "reports:web",
                "http": {"kind": "asgi"},
                "authorized": ABSENT,
                "concurrency": 4,
                "keep_warm_seconds": 60,
            },
        },
    ),
    (
        "pods",
        PODS,
        {
            "web": {
                "kind": "pod",
                "handler": ABSENT,
                "pod": {
                    "kind": "pod",
                    "command": ["python", "-m", "http.server", "8080"],
                    "ports": {"http": 8080},
                    "ssh": True,
                    "health_check": {"path": "/health"},
                    "allow_list": ["10.0.0.0/8"],
                },
                "resources": {"cpu_millis": 500, "memory_mib": 256},
                "keep_warm_seconds": -1,
                "environment": {"MODE": "test"},
                "authorized": False,
                "docker_enabled": True,
                "placement": {"preemptible": False},
                "checkpoint": {"readiness_path": "/ready", "readiness_port": 8080},
            },
            "box": {
                "kind": "pod",
                "pod": {"kind": "devbox"},
                "placement": {"preemptible": False},
                "disks": [{"name": "box", "size_bytes": 10 * 1024**3, "mount_path": "/"}],
            },
            "scratch": ABSENT,
        },
    ),
    (
        "custom-types",
        CUSTOM_TYPES,
        {"echo": {"kind": "function", "handler": "reports:echo"}},
    ),
]


@pytest.mark.parametrize(
    ("source", "expected"),
    [pytest.param(source, expected, id=name) for name, source, expected in SPEC_FIELDS],
)
def test_deploy_maps_each_workload_option_to_its_spec_field(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    fake_api: FakeApi,
    source: str,
    expected: dict[str, object],
) -> None:
    reports = import_project(tmp_path, monkeypatch, "reports", source)
    serve_deployment(fake_api, set())

    reports.app.deploy()

    (request,) = fake_api.calls("POST", "/v1/workspaces/team/apps/reports/deployments")
    specs = {spec["name"]: spec for spec in request.json()["workloads"]}
    for name, fragment in expected.items():
        if fragment is ABSENT:
            assert name not in specs
        else:
            assert _holds(specs[name], fragment), (name, specs[name])


IMAGE_APP = """\
import lazycloud

app = lazycloud.App("reports")
image = lazycloud.Image(python_packages=["numpy"])


@app.function(image=image)
def first(): pass


@app.function(image=lazycloud.Image(python_packages=["numpy"]))
def second(): pass
"""


def _serve_image_build(api: FakeApi, outcome: str) -> None:
    build: dict[str, object] = {
        "id": BUILD_ID,
        "image_id": IMAGE_ID,
        "status": "building",
        "phase": "queued",
        "attempt": 1,
        "created_at": NOW,
    }
    final: dict[str, object] = (
        {"status": "failed", "phase": "finished", "failure": "pip exited with 1"}
        if outcome == "failed"
        else {"status": "succeeded", "phase": "finished"}
    )
    api.route("POST", "/v1/workspaces/team/images/resolve")(
        lambda _: json_reply({"image": image_record(ready=outcome == "ready")})
    )
    api.route("POST", "/v1/workspaces/team/images")(
        lambda _: json_reply({"image": image_record(ready=False), "build": build})
    )
    log: dict[str, object] = {
        "id": 1,
        "attempt": 1,
        "data": "#5 [2/3] RUN pip install numpy",
        "time": NOW,
    }
    streams = [_events(log, dropped=True)] if outcome == "stream dropped" else []
    api.route("GET", f"/v1/workspaces/team/image-builds/{BUILD_ID}/logs")(
        lambda _: streams.pop() if streams else _events(log)
    )
    api.route("GET", f"/v1/workspaces/team/image-builds/{BUILD_ID}")(
        lambda _: json_reply({**build, **final})
    )


@pytest.mark.parametrize("outcome", ["built", "ready", "stream dropped", "failed"])
def test_deploy_builds_each_missing_image_once_and_releases_nothing_when_a_build_fails(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi, outcome: str
) -> None:
    monkeypatch.setenv("LAZYCLOUD_RETRY_DELAY_SECONDS", "0")
    reports = import_project(tmp_path, monkeypatch, "reports", IMAGE_APP)
    serve_deployment(fake_api, set())
    _serve_image_build(fake_api, outcome)
    deployments = "/v1/workspaces/team/apps/reports/deployments"

    if outcome == "failed":
        with pytest.raises(DeploymentOperationError, match=BUILD_ID):
            reports.app.deploy()
        assert fake_api.calls("POST", deployments) == []
        return
    reports.app.deploy()

    (resolve,) = fake_api.calls("POST", "/v1/workspaces/team/images/resolve")
    assert resolve.json()["python_packages"] == ["numpy"]
    builds = fake_api.calls("POST", "/v1/workspaces/team/images")
    assert len(builds) == (0 if outcome == "ready" else 1)
    (deploy,) = fake_api.calls("POST", deployments)
    assert [spec["image"] for spec in deploy.json()["workloads"]] == [
        {"python_version": "3.12", "image_id": IMAGE_ID}
    ] * 2


PINNED_APP = """\
import lazycloud

app = lazycloud.App("reports")


@app.function(machine="pi")
def follows(): pass


@app.function(machine="pi", image=lazycloud.Image(architecture="amd64"))
def chosen(): pass


@app.function(machine="unjoined")
def waits(): pass


@app.function()
def anywhere(): pass
"""


def test_an_image_that_names_no_architecture_is_built_for_the_machine_its_function_is_pinned_to(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi
) -> None:
    reports = import_project(tmp_path, monkeypatch, "reports", PINNED_APP)
    serve_deployment(fake_api, set())
    images = {"amd64": IMAGE_ID, "arm64": "img_" + "a" * 24}
    fake_api.route("POST", "/v1/workspaces/team/images/resolve")(
        lambda request: json_reply(
            {
                "image": {
                    **image_record(ready=True),
                    "id": images[request.json()["architecture"]],
                    "architecture": request.json()["architecture"],
                }
            }
        )
    )
    fake_api.route("GET", "/v1/workspaces/team/machines")(
        lambda _: json_reply(
            {
                "machines": [
                    machine_record(record_id(6), "pi", architecture="arm64"),
                    machine_record(record_id(7), "unjoined"),
                ]
            }
        )
    )

    reports.app.deploy()

    (deploy,) = fake_api.calls("POST", "/v1/workspaces/team/apps/reports/deployments")
    assert {spec["name"]: spec["image"]["image_id"] for spec in deploy.json()["workloads"]} == {
        "follows": images["arm64"],
        "chosen": images["amd64"],
        "waits": images["amd64"],
        "anywhere": images["amd64"],
    }


@pytest.mark.parametrize("authorized", [True, False])
def test_endpoint_request_sends_the_token_only_to_an_authorized_deployment(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi, authorized: bool
) -> None:
    source = (
        REPORTS
        + "\n@app.endpoint(name='api', route='/count')\ndef api(text: str) -> dict: return {}\n"
    )
    reports = import_project(tmp_path, monkeypatch, "reports", source)
    spec: dict[str, object] = {
        "kind": "endpoint",
        "name": "api",
        "handler": "reports:api",
        "source": {"sha256": "0" * 64},
        "image": {"python_version": "3.12"},
        "resources": {"cpu_millis": 250, "memory_mib": 256},
        "http": {"kind": "endpoint"},
        "authorized": authorized,
    }
    url = f"{fake_api.url}/count"
    workload = "/v1/workspaces/team/apps/reports/workloads/endpoint/api"
    fake_api.route("GET", workload)(
        lambda request: json_reply(
            {
                "workload": workload_record(APP_ID, "api", kind="endpoint"),
                "release": {
                    "id": RELEASE_ID,
                    "name": "api",
                    "version": 1,
                    "created_at": NOW,
                    "spec": spec,
                },
                "http": {
                    "url": url,
                    "version_url": url,
                    "release_url": url,
                    "invoke_path": f"{workload}/invoke",
                },
            }
        )
    )
    fake_api.route("POST", "/count")(lambda request: json_reply({"words": 1}))

    response = reports.api.target("deployed").request(text="one")

    assert response.status_code == 200
    (call,) = fake_api.calls("POST", "/count")
    sent = {key.lower(): value for key, value in call.headers.items()}
    assert ("authorization" in sent) is authorized


USER_ERROR: dict[str, object] = {
    "kind": "user_error",
    "type": "ValueError",
    "message": "no sales",
    "traceback": "Traceback (most recent call last):\nValueError: no sales\n",
}


@pytest.mark.parametrize(
    "ending", ["completes", "dropped", "ends early", "fails", "fails without an exception"]
)
def test_remote_returns_the_value_or_raises_the_failure_however_the_run_stream_ends(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    capsys: pytest.CaptureFixture[str],
    fake_api: FakeApi,
    ending: str,
) -> None:
    reports = import_project(tmp_path, monkeypatch, "reports", REPORTS)
    serve_deployment(fake_api, set())
    task_id = record_id(6)
    task = f"/v1/workspaces/team/tasks/{task_id}"
    admitted: list[dict[str, object]] = [
        {"task": task_record(task_id)},
        {"log": log_record(task_id, 1, "summing 3 values")},
    ]
    result = {"encoding": "cloudpickle", "data": _pickled(5500)}
    last: dict[str, dict[str, object]] = {
        "completes": {"task": task_record(task_id, "succeeded"), "result": result},
        "ends early": {"task": task_record(task_id, "running")},
        "fails": {
            "task": task_record(
                task_id,
                "failed",
                failure={**USER_ERROR, "exception": _pickled(ValueError("no sales"))},
            )
        },
        "fails without an exception": {
            "task": task_record(
                task_id,
                "failed",
                failure={"kind": "timeout", "message": "attempt exceeded 120 seconds"},
            )
        },
    }
    events = [*admitted, last[ending]] if ending in last else admitted
    fake_api.route("POST", RUN)(lambda _: _events(*events, dropped=ending == "dropped"))
    fake_api.route("GET", f"{task}/logs")(
        lambda _: json_reply(log_record(task_id, 2, "total ready", "stderr"))
    )
    fake_api.route("GET", task)(lambda _: json_reply(task_record(task_id, "succeeded")))
    fake_api.route("GET", f"{task}/result")(lambda _: json_reply(result))

    if ending == "fails":
        with pytest.raises(ValueError, match="no sales") as raised:
            reports.summarize_sales.remote([])
        cause = raised.value.__cause__
        assert isinstance(cause, RemoteTaskError)
        assert cause.kind == "user_error"
        return
    if ending == "fails without an exception":
        with pytest.raises(RemoteTaskError) as failed:
            reports.summarize_sales.remote([1])
        assert (failed.value.kind, failed.value.type) == ("timeout", None)
        assert failed.value.message == "attempt exceeded 120 seconds"
        return

    assert reports.summarize_sales.remote([1200, 3500, 800]) == 5500

    (run,) = fake_api.calls("POST", RUN)
    body = run.json()
    assert body["release_id"] == RELEASE_ID
    assert body["input"]["encoding"] == "cloudpickle"
    assert pickle.loads(base64.b64decode(body["input"]["data"])) == {
        "args": [[1200, 3500, 800]],
        "kwargs": {},
    }
    stderr = capsys.readouterr().err
    assert stderr.count("summing 3 values") == 1
    if ending != "completes":
        (logs,) = fake_api.calls("GET", f"{task}/logs")
        assert (logs.query["after"], logs.query["follow"]) == (["1"], ["true"])
        assert "total ready" in stderr


def test_map_and_spawn_map_submit_within_the_batch_limit_and_keep_input_order(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi
) -> None:
    reports = import_project(tmp_path, monkeypatch, "reports", REPORTS)
    serve_deployment(fake_api, set())

    @fake_api.route("POST", TASKS)
    def submit(request: ApiRequest) -> Reply:
        return json_reply(
            {"tasks": [task_record(record_id(p["args"][0])) for p in _inputs(request)]}, 201
        )

    failure = {"kind": "user_error", "type": "ValueError", "message": "no sales"}
    waits: list[ApiRequest] = []

    @fake_api.route("POST", WAIT)
    def wait(request: ApiRequest) -> Reply:
        waits.append(request)
        finished: list[dict[str, object]] = []
        for task_id in request.json()["task_ids"]:
            n = int(task_id[-12:])
            if len(waits) <= 2 and n % 2 == 0 and n != 1000:
                continue
            if n == 3:
                finished.append(_finished(task_record(task_id, "failed", failure=failure)))
            elif n == 4:
                finished.append(_finished(task_record(task_id, "cancelled")))
            elif n == 5:
                finished.append({"task": task_record(task_id, "succeeded"), "result_omitted": True})
            else:
                finished.append(_finished(task_record(task_id, "succeeded"), n))
        return json_reply({"tasks": finished, "missing_task_ids": []})

    result = f"/v1/workspaces/team/tasks/{record_id(5)}/result"
    fake_api.route("GET", result)(
        lambda _: json_reply({"encoding": "cloudpickle", "data": _pickled(5)})
    )

    values = reports.summarize_sales.map([[n] for n in range(1001)])
    assert next(values) == 0
    assert fake_api.calls("GET", result) == []
    rest = list(values)

    assert [0, *rest] == [None if n in (3, 4) else n for n in range(1001)]
    assert [len(_inputs(r)) for r in fake_api.calls("POST", TASKS)] == [1000, 1]
    assert len(fake_api.calls("GET", result)) == 1

    calls = reports.summarize_sales.spawn_map([[n] for n in range(1001)])
    assert [call.task_id for call in calls] == [record_id(n) for n in range(1001)]


def test_map_buffers_bounded_inline_results_behind_a_lagging_first_task(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi
) -> None:
    from lazycloud.session import task as task_session

    reports = import_project(tmp_path, monkeypatch, "reports", REPORTS)
    serve_deployment(fake_api, set())
    monkeypatch.setattr(task_session, "MAX_WAIT_BATCH", 10)
    value = bytes(100_000)
    size = len(json.dumps({"encoding": "cloudpickle", "data": _pickled(value)}))
    monkeypatch.setattr(task_session, "MAX_BUFFERED_RESULT_BYTES", 3 * size)
    per_response = 2
    ids = [record_id(n) for n in range(60)]
    fake_api.route("POST", TASKS)(
        lambda _: json_reply({"tasks": [task_record(i) for i in ids]}, 201)
    )
    returned: set[str] = set()
    yielded: list[object] = []
    head_reads: list[int] = []
    most_held = 0

    @fake_api.route("POST", WAIT)
    def wait(request: ApiRequest) -> Reply:
        nonlocal most_held
        requested = request.json()["task_ids"]
        if ids[0] in requested:
            head_reads.append(len(requested))
        finished: list[dict[str, object]] = []
        for task_id in requested:
            if task_id == ids[0] and len(head_reads) < 4:
                continue
            if len(finished) < per_response:
                finished.append(_finished(task_record(task_id, "succeeded"), value))
                returned.add(task_id)
        most_held = max(most_held, len(returned) - len(yielded))
        return json_reply({"tasks": finished, "missing_task_ids": []})

    for result in reports.summarize_sales.map([[n] for n in range(60)]):
        yielded.append(result)

    assert len(yielded) == 60
    assert most_held <= 3 + per_response


def test_calls_inside_a_container_run_the_active_release_as_children(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi
) -> None:
    reports = import_project(tmp_path, monkeypatch, "reports", REPORTS)
    parent = record_id(40)
    monkeypatch.setenv("CONTAINER_ID", "container-1")
    monkeypatch.setenv("TASK_ID", parent)
    fake_api.route("POST", TASKS)(
        lambda _: json_reply({"tasks": [task_record(record_id(41))]}, 201)
    )

    call = reports.summarize_sales.spawn([1])

    assert call.task_id == record_id(41)
    (submit,) = fake_api.calls("POST", TASKS)
    assert "release_id" not in submit.json()
    assert submit.json()["parent_task_id"] == parent
    assert fake_api.calls("POST", "/v1/workspaces/team/sources") == []

    fake_api.route("POST", TASKS)(lambda _: error_reply("not_found", "function not found", 404))
    with pytest.raises(FunctionNotDeployedError, match=r"reports\.summarize_sales"):
        reports.summarize_sales.spawn([1])


class _CallReferences(pickle.Unpickler):
    def persistent_load(self, pid: Any) -> Any:
        return ("resolved", *pid)


def test_function_calls_in_arguments_become_dependencies(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi
) -> None:
    reports = import_project(tmp_path, monkeypatch, "reports", REPORTS)
    serve_deployment(fake_api, set())
    submitted: list[dict[str, Any]] = []

    @fake_api.route("POST", TASKS)
    def submit(request: ApiRequest) -> Reply:
        submitted.extend(request.json()["inputs"])
        return json_reply({"tasks": [task_record(record_id(50 + len(submitted)))]}, 201)

    first = reports.summarize_sales.spawn([1, 2])
    second = reports.summarize_sales.spawn([3])
    reports.summarize_sales.spawn({"totals": [first, second], "again": first})

    dependent = submitted[-1]
    assert dependent["depends_on"] == [first.task_id, second.task_id]
    arguments = _CallReferences(io.BytesIO(base64.b64decode(dependent["data"]))).load()
    reference = ("resolved", "function_call")
    assert arguments["args"] == [
        {
            "totals": [(*reference, first.task_id), (*reference, second.task_id)],
            "again": (*reference, first.task_id),
        }
    ]
    assert "depends_on" not in submitted[0]
    with pytest.raises(TypeError, match="argument of a remote call"):
        pickle.dumps(first)


class _InterruptedTerminal(Terminal):
    def remote_output(self, message: str, *, stream: str = "stdout") -> None:
        raise KeyboardInterrupt


def _interrupt_following(reports: Any, api: FakeApi, monkeypatch: pytest.MonkeyPatch) -> list[str]:
    task_id = record_id(60)
    reports.summarize_sales.terminal = _InterruptedTerminal()
    api.route("POST", RUN)(
        lambda _: _events({"task": task_record(task_id)}, {"log": log_record(task_id, 1, "x")})
    )
    return [task_id]


def _lose_the_stream(reports: Any, api: FakeApi, monkeypatch: pytest.MonkeyPatch) -> list[str]:
    task_id = record_id(60)
    api.route("POST", RUN)(lambda _: _events({"task": task_record(task_id)}, dropped=True))
    api.route("GET", f"/v1/workspaces/team/tasks/{task_id}")(
        lambda _: json_reply(task_record(task_id, "running"))
    )
    api.route("GET", f"/v1/workspaces/team/tasks/{task_id}/logs")(
        lambda _: error_reply("forbidden", "token revoked", 403)
    )
    return [task_id]


def _interrupt_admission(reports: Any, api: FakeApi, monkeypatch: pytest.MonkeyPatch) -> list[str]:
    task_id = record_id(61)

    @api.route("POST", RUN)
    def run(_: ApiRequest) -> Reply:
        press_ctrl_c()
        return _events({"task": task_record(task_id)})

    return [task_id]


def _interrupt_map_twice(reports: Any, api: FakeApi, monkeypatch: pytest.MonkeyPatch) -> list[str]:
    ids = [record_id(70 + n) for n in range(3)]
    api.route("POST", TASKS)(lambda _: json_reply({"tasks": [task_record(i) for i in ids]}, 201))

    @api.route("POST", WAIT)
    def wait(_: ApiRequest) -> Reply:
        press_ctrl_c()
        return json_reply({"tasks": [], "missing_task_ids": []})

    interrupted_once: list[bool] = []

    @api.route("POST", CANCEL)
    def cancel(request: ApiRequest) -> Reply:
        if not interrupted_once:
            interrupted_once.append(True)
            press_ctrl_c()
        return json_reply(task_record(request.path.split("/")[-2], "cancelled"))

    return ids


def _interrupt_a_failed_submission(
    reports: Any, api: FakeApi, monkeypatch: pytest.MonkeyPatch
) -> list[str]:
    from lazycloud.abstractions import function

    monkeypatch.setattr(function, "MAX_SUBMIT_BATCH", 2)
    admitted = [record_id(100), record_id(101)]
    batches: list[ApiRequest] = []

    @api.route("POST", TASKS)
    def submit(request: ApiRequest) -> Reply:
        batches.append(request)
        if len(batches) == 1:
            return json_reply({"tasks": [task_record(i) for i in admitted]}, 201)
        press_ctrl_c()
        return error_reply("internal", "submission failed", 500)

    @api.route("POST", CANCEL)
    def cancel(request: ApiRequest) -> Reply:
        task_id = request.path.split("/")[-2]
        if task_id == admitted[0]:
            press_ctrl_c()
            return error_reply("internal", "cancel failed", 500)
        return json_reply(task_record(task_id, "cancelled"))

    return admitted


@pytest.mark.parametrize(
    ("call", "arrange", "raised"),
    [
        pytest.param("remote", _interrupt_following, KeyboardInterrupt, id="ctrl-c following"),
        pytest.param("remote", _lose_the_stream, ApiError, id="stream lost"),
        pytest.param("remote", _interrupt_admission, KeyboardInterrupt, id="ctrl-c at admission"),
        pytest.param("map", _interrupt_map_twice, KeyboardInterrupt, id="map, ctrl-c twice"),
        pytest.param(
            "spawn_map",
            _interrupt_a_failed_submission,
            KeyboardInterrupt,
            id="ctrl-c in a failed submission",
        ),
    ],
)
def test_an_interrupted_or_lost_call_cancels_every_task_it_started(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    fake_api: FakeApi,
    call: str,
    arrange: Any,
    raised: type[BaseException],
) -> None:
    reports = import_project(tmp_path, monkeypatch, "reports", REPORTS)
    serve_deployment(fake_api, set())
    fake_api.route("POST", CANCEL)(
        lambda request: json_reply(task_record(request.path.split("/")[-2], "cancelled"))
    )
    started = arrange(reports, fake_api, monkeypatch)

    with pytest.raises(raised):
        if call == "remote":
            reports.summarize_sales.remote([1])
        elif call == "map":
            list(reports.summarize_sales.map([[1], [2], [3]]))
        else:
            reports.summarize_sales.spawn_map([[1], [2], [3]])

    cancelled = [r.path.split("/")[-2] for r in fake_api.calls("POST", CANCEL)]
    assert sorted(cancelled) == sorted(started)


def _me(*workspaces: str, owned: str = "") -> Reply:
    listed: list[dict[str, object]] = [
        {
            "id": record_id(index),
            "name": name,
            "state": "active",
            "role": "owner" if name == owned else "member",
            "created_at": NOW,
            "deletable": False,
        }
        for index, name in enumerate(workspaces)
    ]
    return json_reply(
        {
            "user": {
                "id": APP_ID,
                "email": "dev@example.com",
                "display_name": "Dev",
                "avatar_url": "",
                "is_admin": False,
                "status": "active",
                "created_at": NOW,
            },
            "workspaces": listed,
        }
    )


def _device_codes(fake_api: FakeApi, outcomes: list[dict[str, object]]) -> None:
    fake_api.route("POST", "/v1/device-codes")(
        lambda _: json_reply(
            {
                "device_code": "dc_secret",
                "user_code": "BCDF-GHJK",
                "verification_uri": "https://dash.test/activate",
                "verification_uri_complete": "https://dash.test/activate?code=BCDF-GHJK",
                "expires_in_seconds": 900,
                "poll_interval_seconds": 5,
            },
            201,
        )
    )
    answers = iter(outcomes)
    fake_api.route("POST", "/v1/device-codes/token")(lambda _: json_reply(next(answers)))


@pytest.mark.usefixtures("no_sleep")
def test_login_stores_only_a_verified_token_with_the_owned_or_only_workspace(
    monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str], fake_api: FakeApi
) -> None:
    monkeypatch.delenv("LAZYCLOUD_TOKEN")
    monkeypatch.delenv("LAZYCLOUD_WORKSPACE")
    fake_api.route("GET", "/v1/me")(lambda _: _me("analytics"))

    result = invoke_cli("login", "--token", "lc_new-token-value")

    assert result.exit_code == 0, result.output
    (me,) = fake_api.calls("GET", "/v1/me")
    assert me.headers["authorization"] == "Bearer lc_new-token-value"
    profile = get_profile()
    assert (profile.token.get_secret_value(), profile.workspace) == (
        "lc_new-token-value",
        "analytics",
    )

    fake_api.route("GET", "/v1/me")(lambda _: _me("analytics", "billing", owned="billing"))
    result = invoke_cli("login", "--profile", "mine", "--token", "lc_mine-token-1")
    assert result.exit_code == 0, result.output
    assert get_profile("mine").workspace == "billing"

    fake_api.route("GET", "/v1/me")(lambda _: _me("analytics", "billing"))
    result = invoke_cli("login", "--profile", "other", "--token", "lc_other-token-1")
    assert isinstance(result.exception, ClientError)
    assert "analytics, billing" in result.exception.details.hint

    fake_api.route("GET", "/v1/me")(lambda _: error_reply("unauthenticated", "bad token", 401))
    with pytest.raises(SystemExit):
        start(args=["--json", "login", "--token", "lc_bad-token-1"], prog_name="lazycloud")
    assert json.loads(capsys.readouterr().err)["error"]["type"] == "authentication_failed"

    fake_api.route("GET", "/v1/me")(lambda _: _me("analytics", owned="analytics"))
    _device_codes(
        fake_api,
        [
            {"status": "pending", "poll_interval_seconds": 5},
            {"status": "approved", "token": "lc_device-token-1", "poll_interval_seconds": 5},
        ],
    )
    result = invoke_cli("--json", "login", "--profile", "device")
    assert result.exit_code == 0, result.output
    device_calls = [
        *fake_api.calls("POST", "/v1/device-codes"),
        *fake_api.calls("POST", "/v1/device-codes/token"),
    ]
    assert len(device_calls) == 3
    assert all("authorization" not in call.headers for call in device_calls)
    assert fake_api.calls("GET", "/v1/me")[-1].headers["authorization"] == (
        "Bearer lc_device-token-1"
    )
    assert get_profile("device").token.get_secret_value() == "lc_device-token-1"

    for refused in ("denied", "expired"):
        _device_codes(fake_api, [{"status": refused, "poll_interval_seconds": 5}])
        result = invoke_cli("login", "--profile", refused)
        assert isinstance(result.exception, ClientError)
        with pytest.raises(KeyError):
            get_profile(refused)


def test_cli_run_submits_json_arguments_and_task_commands_print_json(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi
) -> None:
    import_project(tmp_path, monkeypatch, "reports", REPORTS)
    serve_deployment(fake_api, set())
    task_id = record_id(11)
    fake_api.route("POST", TASKS)(lambda _: json_reply({"tasks": [task_record(task_id)]}, 201))
    fake_api.route("GET", f"/v1/workspaces/team/tasks/{task_id}/logs")(lambda _: (200, {}, b""))
    fake_api.route("GET", f"/v1/workspaces/team/tasks/{task_id}")(
        lambda _: json_reply(task_record(task_id, "succeeded"))
    )
    fake_api.route("GET", f"/v1/workspaces/team/tasks/{task_id}/result")(
        lambda _: json_reply({"encoding": "json", "value": 6})
    )
    fake_api.route("POST", f"/v1/workspaces/team/tasks/{task_id}/cancel")(
        lambda _: json_reply(task_record(task_id, "cancelled"))
    )

    ran = invoke_cli("--json", "run", "reports:summarize_sales", "[1, 2, 3]")
    result = invoke_cli("--json", "task", "result", task_id)
    cancelled = invoke_cli("--json", "task", "cancel", task_id)

    assert ran.exit_code == 0, ran.output
    assert json.loads(ran.stdout) == 6
    (submit,) = fake_api.calls("POST", TASKS)
    arguments: dict[str, object] = {"args": [[1, 2, 3]], "kwargs": {}}
    assert submit.json() == {
        "inputs": [{"encoding": "json", "value": arguments}],
        "release_id": RELEASE_ID,
    }
    assert result.exit_code == 0, result.output
    assert json.loads(result.stdout) == 6
    assert cancelled.exit_code == 0, cancelled.output
    assert json.loads(cancelled.stdout)["status"] == "cancelled"
    assert fake_api.calls("POST", f"/v1/workspaces/{WORKSPACE}/tasks/{task_id}/cancel")
