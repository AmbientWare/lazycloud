from __future__ import annotations

import json
import sys
import traceback
from collections.abc import Iterator
from datetime import date
from pathlib import Path
from typing import Any

import pytest
from lazycloud.cli.components.errors import ClientError
from lazycloud.cli.main import start
from lazycloud.clients.api import ApiConnectionError, ApiError
from lazycloud.config import ConfigError, get_profile
from lazycloud.exceptions import (
    FunctionOperationError,
    RemoteTaskError,
    TaskCancelledError,
)
from lazycloud.programs import load_program
from lazycloud.session.deployment import DeploymentOperationError
from lazycloud.session.task import FunctionCall, Task
from lazycloud.terminal import Terminal

import lazycloud
from tests.api_server import (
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


def _finished(task: dict[str, object], *value: object) -> dict[str, object]:
    entry: dict[str, object] = {"task": task, "result_omitted": False}
    if value:
        entry["result"] = {"value": value[0]}
    return entry


def _inputs(request: ApiRequest) -> list[dict[str, Any]]:
    return [item["value"] for item in request.json()["inputs"]]


def _events(*events: dict[str, object], dropped: bool = False) -> Reply:
    def lines() -> Iterator[bytes]:
        for event in events:
            yield json.dumps(event).encode() + b"\n"
        if dropped:
            raise StreamAborted

    return 200, {"Content-Type": "application/x-ndjson"}, lines()


PYTHON_SPELLINGS = """\
import lazycloud

app = lazycloud.App("reports")


def announce(ctx):
    print(ctx.hook)


@app.function(
    gpu=[lazycloud.GpuType.RTXPro6000, "nvidia-l40s"],
    autoscaler={"min_containers": 1, "max_containers": 2},
    on_retry=[announce, "reports:announce"],
)
def nightly() -> None:
    pass


@app.function(gpu="L4")
def one() -> None:
    pass
"""


def test_options_in_python_spellings_reach_the_spec(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi
) -> None:
    reports = import_project(tmp_path, monkeypatch, "reports", PYTHON_SPELLINGS)
    serve_deployment(fake_api, set())

    reports.app.deploy()

    (request,) = fake_api.calls("POST", "/v1/workspaces/team/apps/reports/deployments")
    specs = {spec["name"]: spec for spec in request.json()["workloads"]}
    assert specs["nightly"]["resources"]["gpu"] == ["RTXPro6000", "L40S"]
    assert specs["nightly"]["autoscaler"] == {"min_containers": 1, "max_containers": 2}
    assert specs["nightly"]["lifecycle_hooks"]["on_retry"] == ["reports:announce"] * 2
    assert specs["one"]["resources"]["gpu"] == ["L4"]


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


REMOTE_TRACEBACK = 'File "/workspace/reports.py", line 7, in summarize_sales'
USER_ERROR: dict[str, object] = {
    "kind": "user_error",
    "type": "ValueError",
    "message": "no sales",
    "traceback": f"Traceback (most recent call last):\n  {REMOTE_TRACEBACK}\nValueError: no sales",
}


@pytest.mark.parametrize(
    "ending", ["completes", "dropped", "ends early", "fails", "times out", "answers another type"]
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
    result = {"value": 5500}
    last: dict[str, dict[str, object]] = {
        "completes": {"task": task_record(task_id, "succeeded"), "result": result},
        "ends early": {"task": task_record(task_id, "running")},
        "answers another type": {
            "task": task_record(task_id, "succeeded"),
            "result": {"value": "many"},
        },
        "fails": {
            "task": task_record(
                task_id,
                "failed",
                failure=USER_ERROR,
            )
        },
        "times out": {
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
        with pytest.raises(RemoteTaskError, match="no sales") as raised:
            reports.summarize_sales.remote([])
        assert (raised.value.kind, raised.value.type) == ("user_error", "ValueError")
        assert str(raised.value) == f"task {task_id} failed: ValueError: no sales"
        uncaught = "".join(traceback.format_exception(raised.value))
        assert REMOTE_TRACEBACK in uncaught
        return
    if ending == "times out":
        with pytest.raises(RemoteTaskError) as failed:
            reports.summarize_sales.remote([1])
        assert (failed.value.kind, failed.value.type) == ("timeout", None)
        assert failed.value.message == "attempt exceeded 120 seconds"
        return
    if ending == "answers another type":
        with pytest.raises(FunctionOperationError, match=task_id):
            reports.summarize_sales.remote([1])
        return

    assert reports.summarize_sales.remote([1200, 3500, 800]) == 5500

    (run,) = fake_api.calls("POST", RUN)
    body = run.json()
    assert body["release_id"] == RELEASE_ID
    assert body["input"] == {"value": {"args": [[1200, 3500, 800]], "kwargs": {}}}
    stderr = capsys.readouterr().err
    assert stderr.count("summing 3 values") == 1
    if ending != "completes":
        (logs,) = fake_api.calls("GET", f"{task}/logs")
        assert (logs.query["after"], logs.query["follow"]) == (["1"], ["true"])
        assert "total ready" in stderr


@pytest.mark.parametrize(
    ("status", "failure", "error", "shown"),
    [
        ("cancelled", None, f"task {record_id(6)} was cancelled", "cancelled"),
        ("failed", USER_ERROR, "ValueError: no sales", REMOTE_TRACEBACK),
    ],
)
def test_a_task_without_a_value_says_why_in_the_sdk_and_the_cli(
    capsys: pytest.CaptureFixture[str],
    fake_api: FakeApi,
    status: str,
    failure: dict[str, object] | None,
    error: str,
    shown: str,
) -> None:
    task_id = record_id(6)
    fake_api.route("GET", f"/v1/workspaces/team/tasks/{task_id}")(
        lambda _: json_reply(task_record(task_id, status, failure=failure))
    )

    assert Task.from_id(task_id).result().error == error

    with pytest.raises(SystemExit) as stopped:
        start(args=["task", "result", task_id], prog_name="lazycloud")
    assert stopped.value.code not in (0, None)
    assert shown in capsys.readouterr().err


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
            if n == 1003:
                finished.append(_finished(task_record(task_id, "failed", failure=failure)))
            elif n == 1004:
                finished.append(_finished(task_record(task_id, "cancelled")))
            elif n == 5:
                finished.append({"task": task_record(task_id, "succeeded"), "result_omitted": True})
            else:
                finished.append(_finished(task_record(task_id, "succeeded"), n))
        return json_reply({"tasks": finished, "missing_task_ids": []})

    result = f"/v1/workspaces/team/tasks/{record_id(5)}/result"
    fake_api.route("GET", result)(lambda _: json_reply({"value": 5}))

    values = reports.summarize_sales.map([[n] for n in range(1001)])
    assert next(values) == 0
    assert fake_api.calls("GET", result) == []
    rest = list(values)

    assert [0, *rest] == list(range(1001))
    assert [len(_inputs(r)) for r in fake_api.calls("POST", TASKS)] == [1000, 1]
    assert len(fake_api.calls("GET", result)) == 1

    calls = reports.summarize_sales.spawn_map([[n] for n in range(1001)])
    assert [call.task_id for call in calls] == [record_id(n) for n in range(1001)]

    failing = [[1], [1003], [2], [1004]]
    stopped = reports.summarize_sales.map(failing)
    assert next(stopped) == 1
    with pytest.raises(RemoteTaskError, match="no sales"):
        next(stopped)
    kept = list(reports.summarize_sales.map(failing, return_exceptions=True))
    assert [type(value) for value in kept] == [int, RemoteTaskError, int, TaskCancelledError]


def test_map_buffers_bounded_inline_results_behind_a_lagging_first_task(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi
) -> None:
    from lazycloud.session import task as task_session

    reports = import_project(tmp_path, monkeypatch, "reports", REPORTS)
    serve_deployment(fake_api, set())
    monkeypatch.setattr(task_session, "MAX_WAIT_BATCH", 10)
    value = 10**4000
    size = len(json.dumps({"value": value}))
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
    from lazycloud.session import calls

    monkeypatch.setattr(calls, "MAX_SUBMIT_BATCH", 2)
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
        pytest.param("remote", _lose_the_stream, ApiError, id="stream lost"),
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


def test_a_function_looked_up_by_name_runs_its_active_release_and_never_while_code_is_imported(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi
) -> None:
    task_id = record_id(80)
    finished: dict[str, object] = {
        "task": task_record(task_id, "succeeded"),
        "result": {"value": {"day": "2026-01-02"}},
    }
    fake_api.route("POST", RUN)(lambda _: _events({"task": task_record(task_id)}, finished))

    summarize = lazycloud.lookup("reports", "summarize_sales", returns=dict[str, date])

    assert summarize.remote([1]) == {"day": date(2026, 1, 2)}
    (run,) = fake_api.calls("POST", RUN)
    assert run.json() == {"input": {"value": {"args": [[1]], "kwargs": {}}}}

    monkeypatch.chdir(tmp_path)
    monkeypatch.setattr(sys, "path", [str(tmp_path), *sys.path])
    for number, call in enumerate(
        (
            'lazycloud.lookup("reports", "summarize_sales").remote([1])',
            'lazycloud.App("tools").sandbox(name="box").create()',
        )
    ):
        file = tmp_path / f"eager{number}.py"
        file.write_text(f"import lazycloud\n{call}\n", encoding="utf-8")
        with pytest.raises(FunctionOperationError, match="importing"):
            load_program(f"eager{number}", terminal=Terminal(quiet=True))
    assert len(fake_api.requests) == 1


def test_a_rerun_whose_answer_is_lost_is_not_sent_again(fake_api: FakeApi) -> None:
    task_id = record_id(81)

    @fake_api.route("POST", f"/v1/workspaces/team/tasks/{task_id}/rerun")
    def rerun(_: ApiRequest) -> Reply:
        raise StreamAborted

    with pytest.raises(ApiConnectionError):
        FunctionCall(Task.from_id(task_id), read=lambda value: value).rerun()

    assert len(fake_api.requests) == 1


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
        with pytest.raises(ConfigError):
            get_profile(refused)


def test_cli_run_submits_json_arguments_and_task_commands_print_json(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi
) -> None:
    import_project(tmp_path, monkeypatch, "reports", REPORTS)
    serve_deployment(fake_api, set())
    task_id = record_id(11)
    value: dict[str, object] = {"total": 50.5, "note": None, "text": "é" * 200}
    finished: dict[str, object] = {
        "task": task_record(task_id, "succeeded"),
        "result": {"value": value},
    }
    fake_api.route("POST", RUN)(lambda _: _events({"task": task_record(task_id)}, finished))
    fake_api.route("GET", f"/v1/workspaces/team/tasks/{task_id}")(
        lambda _: json_reply(task_record(task_id, "succeeded"))
    )
    fake_api.route("GET", f"/v1/workspaces/team/tasks/{task_id}/result")(
        lambda _: json_reply({"value": value})
    )
    outcomes = iter(["cancelled", "succeeded"])
    fake_api.route("POST", f"/v1/workspaces/team/tasks/{task_id}/cancel")(
        lambda _: json_reply(task_record(task_id, next(outcomes)))
    )

    ran = invoke_cli("--json", "run", "reports.py:summarize_sales", "[1, 2, 3]")
    result = invoke_cli("--json", "task", "result", task_id)
    cancelled = invoke_cli("--json", "task", "cancel", task_id)
    too_late = invoke_cli("task", "cancel", task_id)

    assert ran.exit_code == 0, ran.output
    assert json.loads(ran.stdout) == value
    submit = fake_api.calls("POST", RUN)[0]
    arguments: dict[str, object] = {"args": [[1, 2, 3]], "kwargs": {}}
    assert submit.json() == {
        "input": {"value": arguments},
        "release_id": RELEASE_ID,
    }
    assert result.exit_code == 0, result.output
    assert json.loads(result.stdout) == value
    for shown in (
        invoke_cli("run", "reports.py:summarize_sales", "[1, 2, 3]"),
        invoke_cli("task", "result", task_id),
    ):
        assert json.loads(shown.stdout) == value
    assert cancelled.exit_code == 0, cancelled.output
    assert json.loads(cancelled.stdout)["status"] == "cancelled"
    assert fake_api.calls("POST", f"/v1/workspaces/{WORKSPACE}/tasks/{task_id}/cancel")
    assert "succeeded" in too_late.output


def test_run_prints_a_result_whole_and_apart_from_what_the_program_prints(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi
) -> None:
    (tmp_path / "reports.py").write_text(f"print('loading')\n{REPORTS}", encoding="utf-8")
    monkeypatch.chdir(tmp_path)
    serve_deployment(fake_api, set())
    monkeypatch.setenv("COLUMNS", "80")
    url = "https://files.example.com/" + "a" * 100
    task = record_id(11)
    finished: dict[str, object] = {"task": task_record(task, "succeeded"), "result": {"value": url}}
    fake_api.route("POST", RUN)(lambda _: _events({"task": task_record(task)}, finished))

    machine = invoke_cli("--json", "run", "reports.py:summarize_sales", "[1]")
    sys.modules.pop("reports")
    person = invoke_cli("run", "reports.py:summarize_sales", "[1]")

    assert machine.exit_code == 0, machine.output
    assert json.loads(machine.stdout) == url
    assert url in person.stdout
