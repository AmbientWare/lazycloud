from __future__ import annotations

import json
import sys
import threading
import traceback
from collections.abc import Callable, Iterator
from datetime import date
from pathlib import Path
from urllib.parse import quote

import pytest
from lazycloud._shared.errors import InvalidInputError
from lazycloud.cli.components.errors import ClientError
from lazycloud.cli.main import start
from lazycloud.config import ConfigError, get_profile
from lazycloud.exceptions import (
    ApiConnectionError,
    FunctionOperationError,
    ImageBuildError,
    ProgramError,
    RemoteTaskError,
    SdkError,
)
from lazycloud.programs import load_program
from lazycloud.terminal import Terminal

import lazycloud
from tests.api_server import (
    TEAM,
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
from tests.project import import_project, write_files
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

BUILT_IMAGE = "img_" + "b" * 24
BUILD_ID = "0192f0a0-0000-7000-8000-0000000000b1"
FUNCTION = f"{TEAM}/apps/reports/workloads/function/summarize_sales"
TASKS = f"{FUNCTION}/tasks"
RUN = f"{FUNCTION}/run"
WAIT = f"{TEAM}/tasks/wait"
CANCEL = f"{TEAM}/tasks/[^/]+/cancel"

REPORTS = """\
import lazycloud

app = lazycloud.App("reports")


@app.function()
def summarize_sales(values: list[int]) -> int:
    return sum(values)
"""


def _events(*events: dict[str, object], dropped: bool = False) -> Reply:
    def lines() -> Iterator[bytes]:
        for event in events:
            yield json.dumps(event).encode() + b"\n"
        if dropped:
            raise StreamAborted

    return 200, {"Content-Type": "application/x-ndjson"}, lines()


IMAGE_APP = """\
import lazycloud

app = lazycloud.App("reports")


@app.function(image=lazycloud.Image(python_packages=["numpy"]))
def first(): pass


@app.function(image=lazycloud.Image(python_packages=["numpy"]))
def second(): pass
"""


@pytest.mark.parametrize("status", ["succeeded", "failed"])
def test_deploy_builds_each_missing_image_once_and_releases_nothing_when_a_build_fails(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi, status: str
) -> None:
    reports = import_project(tmp_path, monkeypatch, "reports", IMAGE_APP)
    serve_deployment(fake_api, set())
    missing = {"image": image_record(ready=False)}
    build: dict[str, object] = {
        "id": BUILD_ID,
        "image_id": IMAGE_ID,
        "status": "building",
        "phase": "queued",
        "attempt": 1,
        "created_at": NOW,
    }
    log: dict[str, object] = {"id": 1, "attempt": 1, "data": "pip install numpy", "time": NOW}
    fake_api.route("POST", f"{TEAM}/images/resolve")(lambda _: json_reply(missing))
    fake_api.route("POST", f"{TEAM}/images")(lambda _: json_reply({**missing, "build": build}))
    fake_api.route("GET", f"{TEAM}/image-builds/{BUILD_ID}/logs")(lambda _: _events(log))
    fake_api.route("GET", f"{TEAM}/image-builds/{BUILD_ID}")(
        lambda _: json_reply({**build, "status": status, "phase": "finished"})
    )

    if status == "failed":
        with pytest.raises(ImageBuildError, match=BUILD_ID):
            reports.app.deploy()
    else:
        reports.app.deploy()

    deploys = fake_api.calls("POST", f"{TEAM}/apps/reports/deployments")
    assert len(deploys) == (0 if status == "failed" else 1)
    assert len(fake_api.calls("POST", f"{TEAM}/images")) == 1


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
    fake_api.route("POST", f"{TEAM}/images/resolve")(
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
    fake_api.route("GET", f"{TEAM}/machines")(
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

    (deploy,) = fake_api.calls("POST", f"{TEAM}/apps/reports/deployments")
    assert {spec["name"]: spec["image"]["image_id"] for spec in deploy.json()["workloads"]} == {
        "follows": images["arm64"],
        "chosen": images["amd64"],
        "waits": images["amd64"],
        "anywhere": images["amd64"],
    }


def test_an_option_that_is_refused_raises_an_error_of_the_sdk() -> None:
    policy = lazycloud.RetryPolicy(max_attempts=2)
    refused: list[Callable[[], object]] = [
        lambda: lazycloud.RetryPolicy(max_attempts=0),
        lambda: setattr(policy, "max_attempts", 0),
        lambda: lazycloud.Autoscaler(min_containers=3, max_containers=2),
    ]
    for option in refused:
        with pytest.raises(SdkError):
            option()


IMAGES_APP = f"""\
import lazycloud

app = lazycloud.App("reports")


@app.function(image=lazycloud.Image("{BUILT_IMAGE}"))
def built(): pass


@app.function(image=lazycloud.Image.from_micromamba("environment.yml"))
def conda(): pass


app.devbox("box", root_disk="20Gi", memory="4Gi")
"""


def test_a_plan_asks_about_the_python_that_the_deploy_then_sends(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi
) -> None:
    write_files(tmp_path, {"environment.yml": "dependencies: [python=3.11]\n"})
    monkeypatch.chdir(tmp_path)
    reports = import_project(tmp_path, monkeypatch, "reports", IMAGES_APP)
    serve_deployment(fake_api, set())
    fake_api.route("GET", f"{TEAM}/images/{BUILT_IMAGE}")(
        lambda _: json_reply(image_record(ready=True, image_id=BUILT_IMAGE, python_version="3.13"))
    )

    reports.app.deploy()

    pythons = [
        {spec["name"]: spec["image"].get("python_version") for spec in call.json()["workloads"]}
        for route in ("deployment-plan", "deployments")
        for call in fake_api.calls("POST", f"{TEAM}/apps/reports/{route}")
    ]
    assert pythons == [{"built": "3.13", "conda": "3.11", "box": None}] * 2


def test_a_deployed_endpoint_gives_up_when_its_timeout_passed_in_all(fake_api: FakeApi) -> None:
    given_up = threading.Event()

    def drip() -> Iterator[bytes]:
        for _ in range(100):
            if given_up.wait(0.1):
                return
            yield b" "

    _serve_endpoint(fake_api, authorized=True)
    fake_api.route("POST", "/count")(lambda _: (200, {}, drip()))

    with pytest.raises(ApiConnectionError, match="1 seconds"):
        lazycloud.DeployedEndpoint("reports", "api", timeout=1).request()
    given_up.set()


@pytest.mark.parametrize("authorized", [True, False])
def test_endpoint_request_sends_the_token_only_to_an_authorized_deployment(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi, authorized: bool
) -> None:
    source = (
        REPORTS
        + "\n@app.endpoint(name='api', route='/count')\ndef api(text: str) -> dict: return {}\n"
    )
    reports = import_project(tmp_path, monkeypatch, "reports", source)
    _serve_endpoint(fake_api, authorized=authorized)
    fake_api.route("POST", "/count")(lambda request: json_reply({"words": 1}))

    response = reports.api.target("deployed").request(text="one")

    assert response.status_code == 200
    (call,) = fake_api.calls("POST", "/count")
    sent = {key.lower(): value for key, value in call.headers.items()}
    assert ("authorization" in sent) is authorized


def _serve_endpoint(fake_api: FakeApi, *, authorized: bool) -> None:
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
    workload = f"{TEAM}/apps/reports/workloads/endpoint/api"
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


REMOTE_TRACEBACK = 'File "/workspace/reports.py", line 7, in summarize_sales'
USER_ERROR: dict[str, object] = {
    "kind": "user_error",
    "type": "ValueError",
    "message": "no sales",
    "traceback": f"Traceback (most recent call last):\n  {REMOTE_TRACEBACK}\nValueError: no sales",
}


@pytest.mark.parametrize("ending", ["dropped", "fails", "answers another type"])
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
    task = f"{TEAM}/tasks/{task_id}"
    done = task_record(task_id, "succeeded")
    last: dict[str, dict[str, object]] = {
        "dropped": {"log": log_record(task_id, 1, "summing 3 values")},
        "fails": {"task": task_record(task_id, "failed", failure=USER_ERROR)},
        "answers another type": {"task": done, "result": {"value": "many"}},
    }
    fake_api.route("POST", RUN)(
        lambda _: _events({"task": task_record(task_id)}, last[ending], dropped=ending == "dropped")
    )
    fake_api.route("GET", f"{task}/logs")(
        lambda _: json_reply(log_record(task_id, 2, "total ready", "stderr"))
    )
    fake_api.route("GET", task)(lambda _: json_reply(done))
    fake_api.route("GET", f"{task}/result")(lambda _: json_reply({"value": 5500}))

    if ending == "fails":
        with pytest.raises(RemoteTaskError, match="no sales") as raised:
            reports.summarize_sales.remote([])
        assert (raised.value.kind, raised.value.type) == ("user_error", "ValueError")
        assert REMOTE_TRACEBACK in "".join(traceback.format_exception(raised.value))
    elif ending == "answers another type":
        with pytest.raises(FunctionOperationError, match=task_id):
            reports.summarize_sales.remote([1])
    else:
        assert reports.summarize_sales.remote([1200, 3500, 800]) == 5500
        (logs,) = fake_api.calls("GET", f"{task}/logs")
        assert logs.query["after"] == ["1"]
        stderr = capsys.readouterr().err
        assert stderr.count("summing 3 values") == 1
        assert "total ready" in stderr


@pytest.mark.parametrize(
    ("status", "failure", "shown"),
    [("cancelled", None, "cancelled"), ("failed", USER_ERROR, REMOTE_TRACEBACK)],
)
def test_task_result_of_a_task_without_a_value_fails_and_says_why(
    capsys: pytest.CaptureFixture[str],
    fake_api: FakeApi,
    status: str,
    failure: dict[str, object] | None,
    shown: str,
) -> None:
    task_id = record_id(6)
    fake_api.route("GET", f"{TEAM}/tasks/{task_id}")(
        lambda _: json_reply(task_record(task_id, status, failure=failure))
    )

    with pytest.raises(SystemExit) as stopped:
        start(args=["task", "result", task_id], prog_name="lazycloud")

    assert stopped.value.code not in (0, None)
    assert shown in capsys.readouterr().err


def test_map_and_spawn_map_submit_within_the_batch_limit_and_keep_input_order(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi
) -> None:
    reports = import_project(tmp_path, monkeypatch, "reports", REPORTS)
    serve_deployment(fake_api, set())
    unfinished = {record_id(n) for n in range(0, 1000, 2)}
    omitted = record_id(5)

    @fake_api.route("POST", TASKS)
    def submit(request: ApiRequest) -> Reply:
        inputs = [item["value"]["args"][0] for item in request.json()["inputs"]]
        return json_reply({"tasks": [task_record(record_id(n)) for n in inputs]}, 201)

    @fake_api.route("POST", WAIT)
    def wait(request: ApiRequest) -> Reply:
        finished: list[dict[str, object]] = []
        for task_id in request.json()["task_ids"]:
            if task_id in unfinished:
                unfinished.remove(task_id)
                continue
            value = {} if task_id == omitted else {"result": {"value": int(task_id[-12:])}}
            task = task_record(task_id, "succeeded")
            finished.append({"task": task, "result_omitted": task_id == omitted, **value})
        return json_reply({"tasks": finished, "missing_task_ids": []})

    fake_api.route("GET", f"{TEAM}/tasks/{omitted}/result")(lambda _: json_reply({"value": 5}))
    inputs = [[n] for n in range(1001)]

    assert list(reports.summarize_sales.map(inputs)) == list(range(1001))
    submitted = fake_api.calls("POST", TASKS)
    assert [len(request.json()["inputs"]) for request in submitted] == [1000, 1]

    calls = reports.summarize_sales.spawn_map(inputs)
    assert [call.id for call in calls] == [record_id(n) for n in range(1001)]


def test_map_stops_taking_results_while_its_first_task_lags(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi
) -> None:
    reports = import_project(tmp_path, monkeypatch, "reports", REPORTS)
    serve_deployment(fake_api, set())
    first, *others = [record_id(n) for n in range(800)]
    # The largest result and the most results the platform answers with inline.
    value, most = "x" * (255 << 10), 16
    taken: set[str] = set()
    taken_while_first_lagged = 0
    fake_api.route("POST", TASKS)(
        lambda _: json_reply({"tasks": [task_record(i) for i in (first, *others)]}, 201)
    )

    @fake_api.route("POST", WAIT)
    def wait(request: ApiRequest) -> Reply:
        nonlocal taken_while_first_lagged
        asked = request.json()["task_ids"]
        ready = [task_id for task_id in asked if task_id != first][:most]
        if not ready:
            taken_while_first_lagged = len(taken)
            ready = [first]
        taken.update(ready)
        finished: list[dict[str, object]] = [
            {
                "task": task_record(task_id, "succeeded"),
                "result_omitted": False,
                "result": {"value": 1 if task_id == first else value},
            }
            for task_id in ready
        ]
        return json_reply({"tasks": finished, "missing_task_ids": []})

    assert next(reports.summarize_sales.map([[n] for n in range(800)])) == 1

    assert 0 < taken_while_first_lagged < len(others)


def _interrupt_map_twice(api: FakeApi) -> list[str]:
    ids = [record_id(70 + n) for n in range(3)]
    api.route("POST", TASKS)(lambda _: json_reply({"tasks": [task_record(i) for i in ids]}, 201))

    @api.route("POST", WAIT)
    def wait(_: ApiRequest) -> Reply:
        press_ctrl_c()
        return json_reply({"tasks": [], "missing_task_ids": []})

    @api.route("POST", CANCEL)
    def cancel(request: ApiRequest) -> Reply:
        if len(api.calls("POST", CANCEL)) == 1:
            press_ctrl_c()
        return json_reply(task_record(request.path.split("/")[-2], "cancelled"))

    return ids


def _interrupt_a_failed_submission(api: FakeApi) -> list[str]:
    admitted = [record_id(100), record_id(101)]

    @api.route("POST", TASKS)
    def submit(_: ApiRequest) -> Reply:
        if len(api.calls("POST", TASKS)) == 1:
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
    ("call", "arrange"),
    [
        pytest.param("map", _interrupt_map_twice, id="map, ctrl-c twice"),
        pytest.param(
            "spawn_map", _interrupt_a_failed_submission, id="ctrl-c in a failed submission"
        ),
    ],
)
def test_an_interrupted_call_cancels_every_task_it_started(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    fake_api: FakeApi,
    call: str,
    arrange: Callable[[FakeApi], list[str]],
) -> None:
    monkeypatch.setattr("lazycloud.session.calls.MAX_SUBMIT_BATCH", 2 if call == "spawn_map" else 3)
    reports = import_project(tmp_path, monkeypatch, "reports", REPORTS)
    serve_deployment(fake_api, set())
    started = arrange(fake_api)

    with pytest.raises(KeyboardInterrupt):
        list(getattr(reports.summarize_sales, call)([[1], [2], [3]]))

    cancelled = [r.path.split("/")[-2] for r in fake_api.calls("POST", CANCEL)]
    assert sorted(cancelled) == started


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
        with pytest.raises(ProgramError, match=rf"^eager{number}\.py:2: ") as failed:
            load_program(f"eager{number}", terminal=Terminal(quiet=True))
        assert isinstance(failed.value.__cause__, FunctionOperationError)
    assert len(fake_api.requests) == 1


def test_a_call_runs_on_the_release_of_the_workspace_it_goes_to(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi
) -> None:
    reports = import_project(tmp_path, monkeypatch, "reports", REPORTS)
    task_id = record_id(81)
    finished: dict[str, object] = {
        "task": task_record(task_id, "succeeded"),
        "result": {"value": 1},
    }
    stored: set[str] = set()
    releases = {"team": record_id(82), "lab": record_id(83)}
    for name, release_id in releases.items():
        workspace = f"/v1/workspaces/{name}"
        serve_deployment(fake_api, stored, workspace=workspace)
        release = {"id": release_id, "name": "summarize_sales", "created_at": NOW}
        fake_api.route("POST", f"{workspace}/apps/reports/releases")(
            lambda request, release=release: json_reply({**release, "spec": request.json()})
        )
        fake_api.route("POST", RUN.replace(TEAM, workspace))(
            lambda _: _events({"task": task_record(task_id)}, finished)
        )

    for name in ("team", "lab", "team"):
        monkeypatch.setenv("LAZYCLOUD_WORKSPACE", name)
        assert reports.summarize_sales.remote([1]) == 1

    runs = fake_api.calls("POST", ".*/summarize_sales/run")
    assert [(run.path.split("/")[3], run.json()["release_id"]) for run in runs] == [
        (name, releases[name]) for name in ("team", "lab", "team")
    ]


FILES = """\
import lazycloud
from lazycloud import schema

app = lazycloud.App("reports")


@app.function(inputs=schema.Schema({"file": schema.File()}))
def summarize_sales(file) -> str:
    return file.read().decode()
"""


def test_a_file_argument_is_read_where_it_is_and_a_missing_one_stops_the_call(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi
) -> None:
    reports = import_project(tmp_path, monkeypatch, "reports", FILES)
    serve_deployment(fake_api, set())
    finished: dict[str, object] = {
        "task": task_record(record_id(85), "succeeded"),
        "result": {"value": "alpha"},
    }
    fake_api.route("POST", RUN)(lambda _: _events({"task": task_record(record_id(85))}, finished))
    fake_api.route("GET", "/notes")(lambda _: (200, {}, b"from afar"))
    notes = tmp_path / "notes.txt"
    notes.write_text("alpha", encoding="utf-8")
    looked_up = lazycloud.lookup("reports", "summarize_sales")

    for missing in (tmp_path / "gone.txt", str(tmp_path / "gone.txt")):
        with pytest.raises(InvalidInputError, match=r"gone\.txt"):
            reports.summarize_sales.remote(missing)
    with pytest.raises(InvalidInputError, match=r"gone\.txt"):
        looked_up.remote(tmp_path / "gone.txt")
    assert fake_api.requests == []

    reports.summarize_sales.remote(notes)
    looked_up.remote(notes)
    with notes.open("rb") as opened:
        looked_up.remote(opened)
    sent = [run.json()["input"]["value"]["args"] for run in fake_api.calls("POST", RUN)]
    assert sent == [["YWxwaGE="]] * 3

    assert reports.summarize_sales.local(f"{fake_api.url}/notes") == "from afar"
    (download,) = fake_api.calls("GET", "/notes")
    assert download.headers["user-agent"].startswith("lazycloud")


def test_an_argument_may_have_any_name(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi
) -> None:
    source = """\
import lazycloud

app = lazycloud.App("reports")


@app.function()
def summarize_sales(self: str, func: str, input: str, timeout: str) -> str:
    return self
"""
    reports = import_project(tmp_path, monkeypatch, "reports", source)
    serve_deployment(fake_api, set())
    task_id = record_id(84)
    finished: dict[str, object] = {
        "task": task_record(task_id, "succeeded"),
        "result": {"value": "done"},
    }
    fake_api.route("POST", RUN)(lambda _: _events({"task": task_record(task_id)}, finished))
    names = {"self": "a", "func": "b", "input": "c", "timeout": "d"}

    assert reports.summarize_sales.local(**names) == "a"
    assert reports.summarize_sales.remote(**names) == "done"
    assert lazycloud.lookup("reports", "summarize_sales").remote(**names) == "done"

    assert [run.json()["input"]["value"]["kwargs"] for run in fake_api.calls("POST", RUN)] == [
        names,
        names,
    ]


@pytest.mark.parametrize("written", ["..", "../secrets/key", "not-an-id"])
def test_an_id_that_is_not_one_finds_nothing_and_no_name_reaches_another_route(
    fake_api: FakeApi, written: str
) -> None:
    with pytest.raises(lazycloud.TaskNotFoundError):
        lazycloud.task_from_id(written).info()
    with pytest.raises(lazycloud.ArtifactNotFoundError):
        lazycloud.SavedArtifact(written).info()
    with pytest.raises(lazycloud.SdkError):
        lazycloud.Secret(written).delete()

    assert [request.path for request in fake_api.requests] in (
        [],
        [f"{TEAM}/secrets/{quote(written, safe='')}"],
    )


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
