from __future__ import annotations

import io
import json
import threading
import zipfile
from pathlib import Path

import pytest
from lazycloud.abstractions.serve import serve_workload
from lazycloud.cli.main import start
from lazycloud.exceptions import ProgramError
from lazycloud.programs import load_program
from lazycloud.source_sync import REMOVED_ENTRY
from lazycloud.terminal import Terminal

from tests.api_server import TEAM, ApiRequest, FakeApi, Reply, json_reply, serve_deployment
from tests.project import GO_MAIN, go_program, go_workload, write_files
from tests.records import (
    NOW,
    record_id,
)

PROGRAM = ".lazycloud/app"
TOKEN_VALUE = "registry-token-value"


LIBRARY = 'package library\n\nfunc Version() string { return "v1" }\n'
USE_LIBRARY = (
    'package main\n\nimport "example.com/library"\n\nfunc init() { println(library.Version()) }\n'
)


@pytest.mark.parametrize(
    ("files", "reference", "message"),
    [
        pytest.param(
            {"main.go": GO_MAIN.replace("panic(err)", "panic(missing)")},
            "main.go",
            "undefined: missing",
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
            "without describing its apps",
            id="no-manifest",
        ),
        pytest.param(
            {"manifest.json": json.dumps({"protocol_version": 1, "token": TOKEN_VALUE})},
            "main.go",
            "apps: Field required",
            id="unreadable-manifest",
        ),
        pytest.param(
            go_program(go_workload("add", resources={"cpu_millis": 64000, "memory_mib": 64})),
            "main.go",
            "cpu must be at most",
            id="resource-bounds",
        ),
        pytest.param({}, "../elsewhere/main.go", "outside the current directory", id="go-outside"),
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
    project.mkdir()
    elsewhere.mkdir()
    write_files(project, go_program(go_workload("add")) | files)
    write_files(elsewhere, go_program(go_workload("add")))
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
GO_APPS = {
    "billing": [
        go_workload("add"),
        go_workload("add", "endpoint", http={"kind": "endpoint"}),
        go_workload("sub"),
    ],
    "reports": [go_workload("add")],
}
ADDS = "billing.function.add, {0}:billing.endpoint.add, {0}:reports.function.add"


@pytest.mark.usefixtures("isolated_imports")
@pytest.mark.parametrize("file", ["main", "main.go", "shop.billing", "shop/billing.py"])
def test_a_name_selects_the_same_workloads_in_every_language_and_an_unclear_one_says_what_would(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, file: str
) -> None:
    described: dict[str, object] = {
        "protocol_version": 1,
        "apps": [{"name": app, "workloads": workloads} for app, workloads in GO_APPS.items()],
    }
    (tmp_path / "shop").mkdir()
    write_files(
        tmp_path,
        go_program() | {"manifest.json": json.dumps(described), "shop/billing.py": PYTHON_APPS},
    )
    monkeypatch.chdir(tmp_path)

    for name, selected in {
        "sub": ("billing", "function", "sub"),
        "billing.endpoint.add": ("billing", "endpoint", "add"),
        "reports": ("reports", "function", "add"),
    }.items():
        (app,) = load_program(f"{file}:{name}", terminal=Terminal(quiet=True)).definitions()
        (workload,) = app.functions
        assert (app.app, workload.kind.value, workload.resource_name) == selected

    with pytest.raises(ProgramError) as unclear:
        load_program(f"{file}:add", terminal=Terminal(quiet=True))
    assert ADDS.format(file) in unclear.value.hint


class _ErrorsSeen(Terminal):
    def __init__(self) -> None:
        super().__init__(quiet=True)
        self.errors: list[str] = []
        self.failed = threading.Event()

    def error(self, message: str) -> None:
        self.errors.append(message)
        self.failed.set()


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
