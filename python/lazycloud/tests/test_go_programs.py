from __future__ import annotations

import io
import json
import tarfile
import threading
import zipfile
from pathlib import Path

import pytest
from lazycloud.abstractions.serve import serve_workload
from lazycloud.cli.main import start
from lazycloud.exceptions import ProgramError
from lazycloud.programs import load_program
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


def test_a_go_program_deploys_with_a_build_of_it_for_each_architecture_and_uploads_once(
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

    deployed = invoke_cli("deploy", ".")
    uploads = {r.path.rsplit("/", 1)[1]: r.body for r in fake_api.calls("PUT", "/upload/.*")}
    again = invoke_cli("deploy", ".")

    assert deployed.exit_code == 0, deployed.output
    assert again.exit_code == 0, again.output
    assert len(fake_api.calls("PUT", "/upload/.*")) == len(uploads), "unchanged code uploaded again"
    first, second = fake_api.calls("POST", f"{TEAM}/apps/billing/deployments")
    assert first.json() == second.json()
    workloads = {item["name"]: item for item in first.json()["workloads"]}
    digest = {name: item.pop("source")["sha256"] for name, item in workloads.items()}
    assert workloads == {
        "add": pinned["spec"] | {"image": {"image_id": IMAGE_ID}},
        "sub": go_workload("sub")["spec"] | {"image": {"image_id": IMAGE_ID}},
        "web": empty["spec"] | {"image": {"image_id": IMAGE_ID}},
    }
    for name, architecture in (("add", "arm64"), ("sub", "amd64")):
        archive = zipfile.ZipFile(io.BytesIO(uploads[digest[name]]))
        assert set(archive.namelist()) == {PROGRAM, "go.mod", "main.go", "manifest.json"}
        assert archive.getinfo(PROGRAM).external_attr >> 16 == 0o755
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
            ".",
            "# example.com/billing\n./main.go:13:9: undefined: missing",
            id="compile-error",
        ),
        pytest.param(
            {
                "main.go": 'package main\n\nimport "os"\n\nfunc main() {\n'
                '\tos.Stderr.WriteString("function add: cpu must be positive")\n\tos.Exit(1)\n}\n'
            },
            ".",
            "function add: cpu must be positive",
            id="definition-error",
        ),
        pytest.param(
            {"main.go": "package main\n\nfunc main() {}\n"},
            ".",
            "the program ended without describing its apps",
            id="no-manifest",
        ),
        pytest.param(
            {"manifest.json": json.dumps({"protocol_version": 1, "token": TOKEN_VALUE})},
            ".",
            "apps: Field required; token: Extra inputs are not permitted",
            id="unreadable-manifest",
        ),
        pytest.param(
            go_program(go_workload("add", timeout_seconds=0)),
            ".",
            "function add has invalid options: timeout_seconds: Input should be greater",
            id="invalid-option",
        ),
        pytest.param(
            {"main.go": "package billing\n"}, ".", "not a main package", id="library-package"
        ),
        pytest.param({}, "./empty", "neither a Go main package nor a Python", id="neither"),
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
    write_files(tmp_path, go_program(go_workload("add")) | files)
    (tmp_path / "empty").mkdir()
    monkeypatch.chdir(tmp_path)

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

    assert "https://go.dev/dl" in _deploy_error(capsys, ".")["hint"]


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
        (["2"], [2]),
        (["2", "3"], [2, "3"]),
        (["2", "null"], [2, "null"]),
        (["2", '"quoted"'], [2, "quoted"]),
        ([], None),
        (["2", "3", "4"], None),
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

    result = invoke_cli("--json", "run", ".:add", *arguments)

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

    assert invoke_json("prepare", f"{tmp_path}:add") == {"release_id": RELEASE_ID}

    (release,) = fake_api.calls("POST", f"{TEAM}/apps/billing/releases")
    assert release.json()["handler"] == "add"


ADDS = ["billing.function.add", "billing.endpoint.add", "reports.function.add"]


@pytest.mark.parametrize(
    ("name", "selected"),
    [
        ("sub", ["billing.function.sub"]),
        ("billing.endpoint.add", ["billing.endpoint.add"]),
        ("reports.*", ["reports.function.add"]),
        ("add", ", ".join(f".:{name}" for name in ADDS)),
        ("shop.*", "It defines billing, reports."),
    ],
)
def test_a_reference_names_a_workload_or_an_app_and_an_ambiguous_one_says_what_would(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, name: str, selected: list[str] | str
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
    write_files(tmp_path, go_program() | {"manifest.json": json.dumps(described)})
    monkeypatch.chdir(tmp_path)

    if isinstance(selected, str):
        with pytest.raises(ProgramError) as refused:
            load_program(f".:{name}", terminal=Terminal(quiet=True))
        assert selected in refused.value.hint
        return
    found = load_program(f".:{name}", terminal=Terminal(quiet=True))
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

    deployed = invoke_cli("deploy", ".")

    assert deployed.exit_code == 0, deployed.output
    (sent,) = fake_api.calls("POST", f"{TEAM}/apps/.*/deployments")
    assert sent.path.endswith("/apps/billing/deployments")


def test_a_preview_gets_each_change_in_one_request_and_keeps_the_last_program_that_built(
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
    write_files(project, files | {"use.go": USE_LIBRARY})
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
    synced: list[tuple[dict[str, bytes], str | None]] = []
    arrived = threading.Semaphore(0)

    @fake_api.route("POST", f"{TEAM}/previews/{record_id(7)}/files")
    def sync(request: ApiRequest) -> Reply:
        with tarfile.open(fileobj=io.BytesIO(request.body)) as archive:
            files = {
                item.name: file.read()
                for item in archive
                if (file := archive.extractfile(item)) is not None
            }
        synced.append((files, request.query.get("source", [None])[0]))
        arrived.release()
        return json_reply({"written": len(files), "removed": 0})

    @fake_api.route("GET", f"{TEAM}/previews/{record_id(7)}/output")
    def edit(_: ApiRequest) -> Reply:
        main = project / "main.go"
        main.write_text(GO_MAIN + "\nvar edited = 1\n", encoding="utf-8")
        assert arrived.acquire(timeout=60)
        main.write_text(GO_MAIN + "\nvar edited = missing\n", encoding="utf-8")
        assert terminal.failed.wait(timeout=60)
        main.write_text(GO_MAIN + '\nfunc init() { println("fixed") }\n', encoding="utf-8")
        assert arrived.acquire(timeout=60)
        (library / "library.go").write_text(LIBRARY.replace("v1", "v2"), encoding="utf-8")
        assert arrived.acquire(timeout=60)
        with (project / "model.bin").open("wb") as model:
            model.truncate(40 << 20)
        assert arrived.acquire(timeout=60)
        return 200, {}, b""

    fake_api.route("POST", f"{TEAM}/apps/billing/previews")(lambda _: json_reply(preview, 201))
    fake_api.route("GET", f"{TEAM}/previews/{record_id(7)}")(
        lambda _: json_reply({**preview, "state": "stopped"})
    )

    workload = load_program(".:add", terminal=terminal).only("serve")
    serve_workload(workload, terminal=terminal)

    first, fixed, outside, large = synced
    assert first[0].keys() == fixed[0].keys() == {"main.go", PROGRAM}
    assert first[0][PROGRAM] != fixed[0][PROGRAM]
    assert outside[0].keys() == {PROGRAM}, "a module outside the synced directory is built in"
    assert outside[0][PROGRAM] != fixed[0][PROGRAM]
    assert "undefined: missing" in terminal.errors[0]
    assert large[0] == {}, "a change larger than a request goes in a stored source"
    (stored,) = [r for r in fake_api.calls("PUT", "/upload/.*") if r.path.endswith(str(large[1]))]
    assert zipfile.ZipFile(io.BytesIO(stored.body)).namelist() == ["model.bin"]
