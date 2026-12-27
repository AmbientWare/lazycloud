from __future__ import annotations

import io
import json
import threading
import zipfile
from pathlib import Path

import pytest
from lazycloud.abstractions.serve import serve_workload
from lazycloud.abstractions.workspace_sync import DirectorySync, FileState, WorkspaceSyncError
from lazycloud.cli.main import start
from lazycloud.exceptions import ProgramError
from lazycloud.programs import load_program
from lazycloud.source_sync import REMOVED_ENTRY
from lazycloud.terminal import Terminal

from tests.api_server import TEAM, ApiRequest, FakeApi, Reply, json_reply, serve_deployment
from tests.cli import invoke_cli, invoke_json
from tests.project import GO_MAIN, go_program, go_workload, write_files
from tests.records import (
    IMAGE_ID,
    NOW,
    RELEASE_ID,
    machine_record,
    ndjson,
    record_id,
    task_record,
)

RUN = f"{TEAM}/apps/billing/workloads/function/add/run"
PROGRAM = ".lazycloud/app"
ELF_MACHINES = {"amd64": 62, "arm64": 183}
TOKEN_VALUE = "registry-token-value"

ADD: dict[str, object] = {
    "parameters": [
        {"name": "a", "json_schema": {"type": "integer"}, "required": True, "kind": "either"},
        {"name": "note", "json_schema": {"type": "string"}, "required": False, "kind": "either"},
    ],
    "return_schema": {"type": "integer"},
}


LIBRARY = 'package library\n\nfunc Version() string { return "v1" }\n'
USE_LIBRARY = (
    'package main\n\nimport "example.com/library"\n\nfunc init() { println(library.Version()) }\n'
)


def _elf_machine(program: bytes) -> int:
    assert program[:4] == b"\x7fELF"
    return int.from_bytes(program[18:20], "little")


def test_a_go_program_deploys_with_a_build_of_it_for_each_architecture_its_workloads_run_on(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi
) -> None:
    pinned = go_workload("add", client_contract=ADD, placement={"machine": "pi"})
    pinned["image"] |= {
        "definition": {"base_image_credentials": {"GITHUB_TOKEN": TOKEN_VALUE}},
        "agent_harnesses": ["codex"],
        "context": {"directory": str(tmp_path), "include": ["go.mod"]},
    }
    empty = go_workload("web", "pod")
    empty["sync_source"] = False
    write_files(tmp_path, go_program(pinned, go_workload("sub"), empty))
    (tmp_path / ".lazycloud").mkdir()
    (tmp_path / PROGRAM).write_text("the user's own", encoding="utf-8")
    monkeypatch.chdir(tmp_path)
    serve_deployment(fake_api, set())
    fake_api.route("GET", f"{TEAM}/machines")(
        lambda _: json_reply(
            {"machines": [machine_record(record_id(6), "pi", architecture="arm64")]}
        )
    )

    deployed = invoke_cli("deploy", "main.go")

    assert deployed.exit_code == 0, deployed.output
    uploads = {r.path.rsplit("/", 1)[1]: r.body for r in fake_api.calls("PUT", "/upload/.*")}
    (sent,) = fake_api.calls("POST", f"{TEAM}/apps/billing/deployments")
    workloads = {item["name"]: item for item in sent.json()["workloads"]}
    digest = {name: item.pop("source")["sha256"] for name, item in workloads.items()}
    assert workloads == {
        "add": pinned["spec"] | {"image": {"image_id": IMAGE_ID}},
        "sub": go_workload("sub")["spec"] | {"image": {"image_id": IMAGE_ID}},
        "web": empty["spec"] | {"image": {"image_id": IMAGE_ID}},
    }
    for name, architecture in (("add", "arm64"), ("sub", "amd64")):
        archive = zipfile.ZipFile(io.BytesIO(uploads[digest[name]]))
        assert set(archive.namelist()) == {PROGRAM, "go.mod", "main.go", "manifest.json"}
        assert _elf_machine(archive.read(PROGRAM)) == ELF_MACHINES[architecture]
    assert zipfile.ZipFile(io.BytesIO(uploads[digest["web"]])).namelist() == []
    images = {
        r.json()["architecture"]: r.json()
        for r in fake_api.calls("POST", f"{TEAM}/images/resolve")
        if r.json() != {"architecture": "amd64"}
    }
    assert list(images) == ["arm64"], "an image without options is only an architecture"
    assert "linux-arm64" in json.dumps(images["arm64"]["steps"])
    context = zipfile.ZipFile(io.BytesIO(uploads[images["arm64"]["context"]["sha256"]]))
    assert context.namelist() == ["go.mod"]
    assert images["arm64"]["base_image_credentials"] == {"GITHUB_TOKEN": TOKEN_VALUE}
    assert TOKEN_VALUE not in deployed.output


@pytest.mark.parametrize(
    ("files", "reference", "message"),
    [
        pytest.param(
            {"main.go": GO_MAIN.replace("panic(err)", "panic(missing)")},
            "main.go",
            "# example.com/billing\n./main.go:13:9: undefined: missing",
            id="compile-error",
        ),
        pytest.param(
            {
                "main.go": 'package main\n\nimport "os"\n\nfunc main() {\n'
                '\tos.Stderr.WriteString("function add: cpu must be positive")\n\tos.Exit(1)\n}\n'
            },
            "main.go",
            "function add: cpu must be positive",
            id="definition-error",
        ),
        pytest.param(
            {"main.go": "package main\n\nfunc main() {}\n"},
            "main.go",
            "the program ended without describing its apps",
            id="no-manifest",
        ),
        pytest.param(
            {"manifest.json": json.dumps({"protocol_version": 1, "token": TOKEN_VALUE})},
            "main.go",
            "apps: Field required; token: Extra inputs are not permitted",
            id="unreadable-manifest",
        ),
        pytest.param(
            go_program(go_workload("add", timeout_seconds=0)),
            "main.go",
            "function add has invalid options: timeout_seconds: Input should be greater",
            id="invalid-option",
        ),
        pytest.param(
            go_program(go_workload("add", resources={"cpu_millis": 64000, "memory_mib": 64})),
            "main.go",
            "cpu must be at most 32, not 64; memory must be at least 128 MiB, not 64 MiB",
            id="resource-bounds",
        ),
        pytest.param(
            {"main.go": "package billing\n"}, "main.go", "not a main package", id="library-package"
        ),
        pytest.param({}, "../elsewhere/main.go", "outside the current directory", id="go-outside"),
        pytest.param({}, "../elsewhere/app.py", "outside the current directory", id="py-outside"),
        pytest.param({}, "empty", "there is no file empty.py or empty.go", id="directory"),
        pytest.param({}, ".", "'.' is not a reference", id="current-directory"),
        pytest.param({"main.py": ""}, "main", "main names several files", id="two-files"),
        pytest.param({}, "gone.go", "there is no file gone.go", id="no-file"),
    ],
)
def test_a_program_that_cannot_be_read_says_why_and_calls_no_api(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    fake_api: FakeApi,
    capsys: pytest.CaptureFixture[str],
    files: dict[str, str],
    reference: str,
    message: str,
) -> None:
    project, elsewhere = tmp_path / "project", tmp_path / "elsewhere"
    (project / "empty").mkdir(parents=True)
    elsewhere.mkdir()
    write_files(project, go_program(go_workload("add")) | files)
    write_files(elsewhere, go_program(go_workload("add")) | {"app.py": PYTHON_APPS})
    monkeypatch.chdir(project)

    error = _deploy_error(capsys, reference)

    assert message in error["message"]
    assert TOKEN_VALUE not in json.dumps(error)
    assert fake_api.requests == []


def test_a_go_program_without_the_go_command_says_how_to_install_it(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    write_files(tmp_path, go_program(go_workload("add")))
    monkeypatch.chdir(tmp_path)
    monkeypatch.setenv("PATH", str(tmp_path))

    assert "https://go.dev/dl" in _deploy_error(capsys, "main.go")["hint"]


def _deploy_error(capsys: pytest.CaptureFixture[str], reference: str) -> dict[str, str]:
    with pytest.raises(SystemExit) as exited:
        start(["--json", "deploy", reference])
    assert exited.value.code == 2
    captured = capsys.readouterr()
    assert captured.out == ""
    return json.loads(captured.err.splitlines()[-1])["error"]


@pytest.mark.parametrize(
    ("arguments", "sent"),
    [
        (["2", "3"], [2, "3"]),
        (["2", "null"], [2, "null"]),
        (["2", '"quoted"'], [2, "quoted"]),
        ([], None),
    ],
)
def test_run_calls_the_working_tree_with_arguments_as_the_client_contract_declares_them(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    fake_api: FakeApi,
    arguments: list[str],
    sent: list[object] | None,
) -> None:
    write_files(tmp_path, go_program(go_workload("add", client_contract=ADD)))
    monkeypatch.chdir(tmp_path)
    serve_deployment(fake_api, set())
    task = record_id(11)
    fake_api.route("POST", RUN)(
        lambda _: (
            200,
            {"Content-Type": "application/x-ndjson"},
            ndjson(
                {"task": task_record(task)},
                {"task": task_record(task, "succeeded"), "result": {"value": 5}},
            ),
        )
    )

    result = invoke_cli("--json", "run", "main:add", *arguments)

    calls = fake_api.calls("POST", RUN)
    if sent is None:
        assert result.exit_code != 0
        assert fake_api.requests == []
        return
    assert result.exit_code == 0, result.output
    assert json.loads(result.stdout) == 5
    assert [call.json() for call in calls] == [
        {"input": {"value": {"args": sent, "kwargs": {}}}, "release_id": RELEASE_ID}
    ]


def test_prepare_prints_the_release_of_the_working_tree(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi
) -> None:
    write_files(tmp_path, go_program(go_workload("add")))
    monkeypatch.chdir(tmp_path.parent)
    serve_deployment(fake_api, set())

    assert invoke_json("prepare", f"{tmp_path}/main.go:add") == {"release_id": RELEASE_ID}

    (release,) = fake_api.calls("POST", f"{TEAM}/apps/billing/releases")
    assert release.json()["handler"] == "add"


ADDS = "billing.function.add", "billing.endpoint.add", "reports.function.add"
PYTHON_APPS = """\
from lazycloud import App

billing = App("billing")
other = App("reports")

@billing.function(name="add")
def plus(): ...

@billing.endpoint(name="add")
def add(): ...

@billing.function()
def sub(): ...

@other.function(name="add")
def total(): ...
"""


@pytest.mark.usefixtures("isolated_imports")
@pytest.mark.parametrize(
    "file", ["main", "main.go", "shop.billing", "shop/billing", "shop/billing.py"]
)
@pytest.mark.parametrize(
    ("name", "selected"),
    [
        ("sub", ["billing.function.sub"]),
        ("billing.endpoint.add", ["billing.endpoint.add"]),
        ("reports", ["reports.function.add"]),
        ("reports.*", ["reports.function.add"]),
        ("add", ADDS),
        ("shop", ("billing", "reports", *ADDS[:2], "sub", ADDS[2])),
    ],
)
def test_a_name_selects_an_app_or_a_workload_and_one_that_does_not_says_what_would(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    file: str,
    name: str,
    selected: list[str] | tuple[str, ...],
) -> None:
    apps = {
        "billing": [
            go_workload("add"),
            go_workload("add", "endpoint", http={"kind": "endpoint"}),
            go_workload("sub"),
        ],
        "reports": [go_workload("add")],
    }
    described: dict[str, object] = {
        "protocol_version": 1,
        "apps": [{"name": app, "workloads": workloads} for app, workloads in apps.items()],
    }
    manifest = {"manifest.json": json.dumps(described)}
    (tmp_path / "shop").mkdir()
    write_files(tmp_path, go_program() | manifest | {"shop/billing.py": PYTHON_APPS})
    monkeypatch.chdir(tmp_path)

    if isinstance(selected, tuple):
        with pytest.raises(ProgramError) as refused:
            load_program(f"{file}:{name}", terminal=Terminal(quiet=True))
        assert ", ".join(f"{file}:{choice}" for choice in selected) in refused.value.hint
        return
    found = load_program(f"{file}:{name}", terminal=Terminal(quiet=True))
    assert [
        f"{app.app}.{item.kind.value}.{item.resource_name}"
        for app in found.definitions()
        for item in app.functions
    ] == selected


class _ErrorsSeen(Terminal):
    def __init__(self) -> None:
        super().__init__(quiet=True)
        self.errors: list[str] = []
        self.failed = threading.Event()

    def error(self, message: str) -> None:
        self.errors.append(message)
        self.failed.set()


def test_a_deploy_leaves_out_an_app_of_only_sandboxes(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi
) -> None:
    files = go_program(go_workload("add"))
    manifest = json.loads(files["manifest.json"])
    manifest["apps"].append({"name": "tools", "workloads": [go_workload("box", "sandbox")]})
    write_files(tmp_path, files | {"manifest.json": json.dumps(manifest)})
    monkeypatch.chdir(tmp_path)
    serve_deployment(fake_api, set())

    deployed = invoke_cli("deploy", "main.go")

    assert deployed.exit_code == 0, deployed.output
    (sent,) = fake_api.calls("POST", f"{TEAM}/apps/.*/deployments")
    assert sent.path.endswith("/apps/billing/deployments")


def test_a_preview_gets_all_that_changed_since_it_began_and_keeps_the_last_program_that_built(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi
) -> None:
    project, library = tmp_path / "project", tmp_path / "library"
    project.mkdir()
    library.mkdir()
    write_files(library, {"go.mod": "module example.com/library\n", "library.go": LIBRARY})
    files = go_program(go_workload("add"))
    files["go.mod"] += (
        "\nrequire example.com/library v0.0.0\n\nreplace example.com/library => ../library\n"
    )
    write_files(project, files | {"use.go": USE_LIBRARY, "notes.txt": "draft"})
    monkeypatch.chdir(project)
    serve_deployment(fake_api, set())
    terminal = _ErrorsSeen()
    preview = {
        "id": record_id(7),
        "app": "billing",
        "name": "add",
        "kind": "function",
        "state": "ready",
        "url": "https://preview.example.test/add",
        "created_at": NOW,
    }
    answers = [
        json_reply({**preview, "state": "starting"}),
        json_reply({"error": {"code": "internal", "message": "no disk left"}}, 500),
        json_reply({**preview, "state": "stopped", "error": "exit code 1", "expires_at": NOW}),
    ]
    ended = threading.Event()
    synced: list[str] = []
    arrived = threading.Semaphore(0)

    @fake_api.route("POST", f"{TEAM}/previews/{record_id(7)}/files")
    def sync(request: ApiRequest) -> Reply:
        synced.append(json.loads(request.body)["source"])
        arrived.release()
        return answers.pop(0)

    @fake_api.route("GET", f"{TEAM}/previews/{record_id(7)}")
    def poll(_: ApiRequest) -> Reply:
        arrived.release()
        return json_reply({**preview, "state": "stopped"} if ended.is_set() else preview)

    def change(path: Path, text: str, requests: int = 1) -> None:
        path.write_text(text, encoding="utf-8")
        for _ in range(requests):
            assert arrived.acquire(timeout=60)

    @fake_api.route("GET", f"{TEAM}/previews/{record_id(7)}/output")
    def edit(_: ApiRequest) -> Reply:
        change(project / "main.go", GO_MAIN + "\nvar edited = 1\n", requests=2)
        change(project / "main.go", GO_MAIN + "\nvar edited = missing\n", requests=0)
        assert terminal.failed.wait(timeout=60)
        terminal.failed.clear()
        (project / "notes.txt").unlink()
        change(project / "main.go", GO_MAIN + '\nfunc init() { println("fixed") }\n')
        assert terminal.failed.wait(timeout=60)
        terminal.failed.clear()
        change(library / "library.go", LIBRARY.replace("v1", "v2"))
        assert terminal.failed.wait(timeout=60)
        ended.set()
        return 200, {}, b""

    fake_api.route("POST", f"{TEAM}/apps/billing/previews")(lambda _: json_reply(preview, 201))

    workload = load_program("main.go:add", terminal=terminal).only("serve")
    serve_workload(workload, terminal=terminal)

    stored = {
        request.path.rsplit("/", 1)[-1]: zipfile.ZipFile(io.BytesIO(request.body))
        for request in fake_api.calls("PUT", "/upload/.*")
    }
    first, fixed, outside = (stored[source] for source in synced)
    assert set(first.namelist()) == {"main.go", PROGRAM}
    assert set(fixed.namelist()) == set(outside.namelist()) == {"main.go", "notes.txt", PROGRAM}
    assert outside.getinfo("notes.txt").comment == REMOVED_ENTRY
    assert outside.read("main.go") == fixed.read("main.go") != first.read("main.go")
    assert outside.read(PROGRAM) != fixed.read(PROGRAM), "another folder's module is built in"
    broken, unsynced, failed = terminal.errors
    assert "undefined: missing" in broken
    assert "no disk left" in unsynced
    assert "exit code 1" in failed, "serve says why the preview gave up and waits"


class _RefusedSync(DirectorySync):
    def __init__(self, root: Path) -> None:
        super().__init__(root, synced={})
        self.refused: list[list[str]] = []
        self.heard = threading.Semaphore(0)
        self.looked_again = threading.Event()

    def files(self) -> dict[str, FileState]:
        self.looked_again.set()
        return super().files()

    def apply(self, changed: list[str], removed: list[str]) -> None:
        self.refused.append(changed)
        raise ProgramError("it does not build")

    def failed(self, failure: Exception) -> None:
        self.looked_again.clear()
        (self.root / ".lazycloud" / "build.log").write_text(str(failure))
        self.heard.release()


def test_a_change_that_cannot_be_synced_is_reported_once_until_the_files_change_again(
    tmp_path: Path,
) -> None:
    (tmp_path / ".lazycloud").mkdir()
    (tmp_path / "a.py").write_text("a")
    sync = _RefusedSync(tmp_path)
    sync.start()
    try:
        assert sync.heard.acquire(timeout=60)
        assert sync.looked_again.wait(timeout=60)
        (tmp_path / "b.py").write_text("b")
        assert sync.heard.acquire(timeout=60)
        assert sync.looked_again.wait(timeout=60)
    finally:
        sync.stop()
    assert sync.refused == [["a.py"], ["a.py", "b.py"]]
    assert not sync.heard.acquire(blocking=False)
    with pytest.raises(WorkspaceSyncError, match="it does not build"):
        sync.raise_if_failed()
