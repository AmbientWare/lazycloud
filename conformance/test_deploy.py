from __future__ import annotations

import hashlib
import io
import json
import os
import shlex
import subprocess
import sys
import threading
import zipfile
from collections.abc import Iterator
from contextlib import contextmanager
from fnmatch import fnmatchcase
from pathlib import Path
from typing import Any

import pytest
import yaml

from tests.api_server import (
    TEAM,
    TOKEN,
    WORKSPACE,
    ApiRequest,
    FakeApi,
    Reply,
    error_reply,
    json_reply,
    running_fake_api,
    serve_deployment,
)
from tests.databases_api import serve_databases
from tests.records import container_record, image_record, process_record

SUITE = Path(__file__).parent
LANGUAGES: dict[str, Any] = json.loads((SUITE / "languages.json").read_text())
EXPECTED: dict[str, Any] = json.loads((SUITE / "options.json").read_text())
NAMES: dict[str, Any] = json.loads((SUITE / "names.json").read_text())
Json = dict[str, Any]
Surface = dict[str, list[str] | None]
ABSENT = object()
SEARCHED = os.pathsep.join([str(Path(sys.executable).parent), os.environ["PATH"]])
# What the platform fills in itself and no SDK sends.
INTERNAL_OPTIONS = {
    "image.reference",
    "pod.database",
    "pod.database.durable",
    "pod.database.engine",
    "pod.database.size",
}
PARTICULAR = {"runtime", "handler", "source"}
SANDBOXES = ["empty", "workshop", "sealed"]
ELF_MACHINES = {"amd64": 62, "arm64": 183}
PROGRAM_LIMIT = 60
SANDBOX_ID = "00000000-0000-4000-8000-000000000001"
STOPPED_ID = "00000000-0000-4000-8000-000000000002"
SAVED_ID = "00000000-0000-4000-8000-000000000003"
FAILED_ID = "00000000-0000-4000-8000-000000000004"
SANDBOX_COMMANDS = """
/workspace docker info
/workspace docker info
/workspace docker images
/srv docker run --detach --rm --name web --publish 127.0.0.1:53:53/udp --publish 8080:80 \
--env A=x=1 --env B=2 --volume /data:/d:ro nginx serve 'a b'
/workspace docker run nginx
/workspace docker build -t app -f web/Dockerfile --build-arg V=1 web
/workspace docker build -t app .
/workspace docker pull nginx
/workspace docker push nginx
/workspace docker tag a b
/workspace docker ps
/workspace docker ps --all
/workspace docker logs web
/workspace docker exec web ls -l
/workspace docker stop a b
/workspace docker rm --force a b
/workspace docker rmi a
/workspace docker volume create v
/workspace docker volume ls
/workspace docker volume rm v w
/workspace docker compose -f docker-compose.yml up --detach
/srv docker compose -f dev.yml up --build
/workspace docker compose -f docker-compose.yml down --volumes --remove-orphans
/workspace docker compose -f docker-compose.yml logs --tail 0 web
/srv docker compose -f dev.yml logs --follow
/workspace docker compose -f docker-compose.yml ps
/workspace docker compose -f docker-compose.yml build --no-cache --pull
/srv python3 -c 'print(1)' {'A': '1'}
"""
CLI = """
import httpx
from lazycloud.cli.main import start

def releases(url, **_):
    assert url == "https://registry.npmjs.org/@openai%2Fcodex", url
    listing = {
        "dist-tags": {"latest": "1.2.3"},
        "versions": {"1.2.3": {}},
        "time": {"1.2.3": "2026-01-01T00:00:00Z"},
    }
    return httpx.Response(200, json=listing, request=httpx.Request("GET", url))

httpx.get = releases
start()
"""
COMPOSE_FILE = b"services:\n  web: {image: nginx}\n  db: {image: postgres}\nvolumes: {data: {}}\n"


def serve_sandbox(api: FakeApi, sandbox: str) -> None:
    ready = container_record(
        SANDBOX_ID, SANDBOX_ID, "ready", name="scratch", kind="sandbox", keep_warm_seconds=600
    )
    api.route("POST", f"{sandbox}/connect")(lambda request: json_reply(ready))
    api.route("GET", sandbox)(lambda request: json_reply(ready))


@contextmanager
def running_platform() -> Iterator[FakeApi]:
    with running_fake_api() as api:
        serve_databases(api)
        serve_deployment(api, set())

        @api.route("POST", f"{TEAM}/images/resolve")
        def resolve(request: ApiRequest) -> Reply:
            architecture = request.json()["architecture"]
            resolved = image_record(
                ready=True, architecture=architecture, image_id=image_id(request)
            )
            return json_reply({"image": resolved})

        @api.route("GET", f"{TEAM}/images/img_[0-9a-f]+")
        def image(request: ApiRequest) -> Reply:
            return json_reply(image_record(ready=True, image_id=request.path.rsplit("/", 1)[1]))

        yield api


def image_id(request: ApiRequest) -> str:
    return "img_" + hashlib.sha256(request.body).hexdigest()[:24]


def environment(api: FakeApi, home: Path) -> dict[str, str]:
    inherited = {k: v for k, v in os.environ.items() if not k.startswith(("LAZYCLOUD_", "AWS_"))}
    return {
        **inherited,
        "PATH": SEARCHED,
        "LAZYCLOUD_HOME": str(home),
        "LAZYCLOUD_ENDPOINT": api.url,
        "LAZYCLOUD_TOKEN": TOKEN,
        "LAZYCLOUD_WORKSPACE": WORKSPACE,
        "REGISTRY_USERNAME": "robot",
        "REGISTRY_PASSWORD": "sesame",
    }


def run(api: FakeApi, directory: Path, home: Path, *command: str) -> str:
    done = subprocess.run(
        command, cwd=directory, env=environment(api, home), capture_output=True, text=True
    )
    assert done.returncode == 0, f"{directory}: {command}\n{done.stdout}\n{done.stderr}"
    return done.stdout


@pytest.fixture(scope="module")
def options_deployed(
    request: pytest.FixtureRequest, tmp_path_factory: pytest.TempPathFactory
) -> list[ApiRequest]:
    directory, home = SUITE / request.param / "options", tmp_path_factory.mktemp("home")
    # An image's context holds its files' modes, which git leaves to the machine's umask.
    for file in (directory / "files").iterdir():
        file.chmod(0o644)
    with running_platform() as api:
        run(api, directory, home, sys.executable, "-c", CLI, "deploy")
        for sandbox in SANDBOXES:
            run(api, directory, home, "lazycloud", "prepare", f"app:{sandbox}")
    return api.requests


def asked_for(requests: list[ApiRequest]) -> dict[str, Json]:
    asked: dict[str, Json] = {}
    images: dict[str, Json] = {}
    specs: list[Json] = []
    for request in (request for request in requests if request.method == "POST"):
        match request.path.removeprefix(TEAM).split("/")[1:]:
            case ["images", "resolve"]:
                images[image_id(request)] = request.json()
            case ["databases"]:
                asked[f"database {request.json()['name']}"] = request.json()
            case ["databases", _, "credentials"]:
                asked[f"credential {request.json()['name']}"] = request.json()
            case ["apps", app, "deployments"]:
                body = request.json()
                specs += body.pop("workloads")
                asked[f"app {app}"] = body
            case ["apps", _, "releases"]:
                specs.append(request.json())
            case _:
                pass
    for spec in specs:
        built = spec["image"].pop("image_id")
        spec["image"] = images.get(built, {"image_id": built})
        asked[f"{spec['kind']} {spec['name']}"] = spec
    return asked


def neutral(spec: Json, own_image: Json) -> Json:
    kept = {k: v for k, v in spec.items() if k not in PARTICULAR}
    if image := kept.get("image"):
        kept["image"] = {k: v for k, v in image.items() if own_image.get(k) != v}
    if hooks := kept.get("lifecycle_hooks"):
        kept["lifecycle_hooks"] = {event: len(names) for event, names in hooks.items()}
    if contract := kept.get("client_contract"):
        kept["client_contract"] = {
            "parameters": [
                {**parameter, "json_schema": plain(parameter["json_schema"], {})}
                for parameter in contract["parameters"]
            ],
            "return_schema": plain(contract["return_schema"], {}),
        }
    return kept


def plain(schema: Json, defs: Json) -> Json:
    node = {key: value for key, value in schema.items() if key != "title"}
    defs = node.pop("$defs", defs)
    if "$ref" in node:
        name = node.pop("$ref").rsplit("/", 1)[1]
        rest = {key: value for key, value in defs.items() if key != name}
        return plain({**defs[name], **node}, rest) if name in defs else {"$ref": name, **node}
    choices = [choice for choice in node.pop("anyOf", []) if choice != {"type": "null"}]
    if len(choices) == 1:
        return plain({**choices[0], **node}, defs)
    if choices:
        node["anyOf"] = [plain(choice, defs) for choice in choices]
    # Python leaves out the default a factory makes.
    if node.get("default") in ([], {}):
        del node["default"]
    if "properties" in node:
        node["properties"] = {k: plain(v, defs) for k, v in node["properties"].items()}
    for key in ("items", "additionalProperties"):
        if isinstance(node.get(key), dict):
            node[key] = plain(node[key], defs)
    return node


def differences(want: Any, got: Any, where: str = "") -> Iterator[str]:
    match want, got:
        case {}, {}:
            for key in want | got:
                path = f"{where}.{key}" if where else key
                yield from differences(want.get(key, ABSENT), got.get(key, ABSENT), path)
        case [*_], [*_] if len(want) == len(got):
            for index in range(len(want)):
                yield from differences(want[index], got[index], f"{where}[{index}]")
        case _ if want != got:
            sent, expected = (
                "nothing" if side is ABSENT else json.dumps(side) for side in (got, want)
            )
            yield f"{where}: {sent}; want {expected}"
        case _:
            pass


@pytest.mark.parametrize(
    ("options_deployed", "own_image"),
    [(name, entry.get("image", {})) for name, entry in LANGUAGES.items()],
    indirect=["options_deployed"],
)
def test_every_language_deploys_the_same_workloads(
    options_deployed: list[ApiRequest], own_image: Json
) -> None:
    asked = {name: neutral(spec, own_image) for name, spec in asked_for(options_deployed).items()}
    assert not list(differences(EXPECTED, asked))


def options(schemas: Json, schema: Json, where: str, inside: tuple[str, ...] = ()) -> Iterator[str]:
    if "$ref" in schema:
        name = schema["$ref"].rsplit("/", 1)[1]
        if name not in inside:
            yield from options(schemas, schemas[name], where, (*inside, name))
        return
    for part in (*schema.get("allOf", []), *schema.get("anyOf", []), *schema.get("oneOf", [])):
        yield from options(schemas, part, where, inside)
    if "items" in schema:
        yield from options(schemas, schema["items"], where, inside)
    for name, option in schema.get("properties", {}).items():
        path = f"{where}.{name}" if where else name
        yield path
        yield from options(schemas, option, path, inside)


def set_in(value: Any, where: str = "") -> Iterator[str]:
    match value:
        case {}:
            for key, inner in value.items():
                path = f"{where}.{key}" if where else key
                yield path
                yield from set_in(inner, path)
        case [*_]:
            for inner in value:
                yield from set_in(inner, where)
        case _:
            pass


def test_the_options_app_sets_every_option_of_the_contract() -> None:
    contract = yaml.safe_load((SUITE.parent / "contracts" / "openapi.yaml").read_text())
    schemas = contract["components"]["schemas"]
    used = {path for spec in EXPECTED.values() if "kind" in spec for path in set_in(spec)}
    declared = set(options(schemas, schemas["WorkloadSpec"], ""))
    unset = {path for path in declared - used if path.split(".")[0] not in PARTICULAR}
    assert unset == INTERNAL_OPTIONS, (
        "set each new option in options.json and options/ of every language"
    )
    assert set(schemas["Runtime"]["enum"]) == LANGUAGES.keys()


@pytest.mark.parametrize(
    ("options_deployed", "path"),
    [(name, entry["program"]) for name, entry in LANGUAGES.items() if "program" in entry],
    indirect=["options_deployed"],
)
def test_a_workloads_source_holds_its_program_for_its_images_architecture(
    options_deployed: list[ApiRequest], path: str
) -> None:
    uploads = {r.path.rsplit("/", 1)[1]: r.body for r in options_deployed if r.method == "PUT"}
    architectures: set[str] = set()
    for name, spec in asked_for(options_deployed).items():
        if "handler" not in spec:
            continue
        with zipfile.ZipFile(io.BytesIO(uploads[spec["source"]["sha256"]])) as archive:
            mode = archive.getinfo(path).external_attr >> 16 & 0o777
            header = archive.read(path)[:20]
        architecture = spec["image"]["architecture"]
        architectures.add(architecture)
        assert mode == 0o755, name
        assert header[:4] == b"\x7fELF", name
        assert int.from_bytes(header[18:20], "little") == ELF_MACHINES[architecture], name
    assert architectures == ELF_MACHINES.keys()


@pytest.mark.parametrize("language", LANGUAGES)
def test_unchanged_source_is_uploaded_once_with_its_checksum_and_never_the_token(
    tmp_path: Path, language: str
) -> None:
    with running_platform() as api:
        for _ in range(2):
            run(api, SUITE / language, tmp_path, "lazycloud", "deploy")
    uploads = [request for request in api.requests if request.method == "PUT"]
    digests = [hashlib.sha256(upload.body).hexdigest() for upload in uploads]
    assert digests
    assert len(set(digests)) == len(digests)
    for upload, digest in zip(uploads, digests, strict=True):
        assert upload.path.endswith(f"/{digest}")
        assert upload.headers["x-amz-checksum-sha256"] == digest
        assert TOKEN not in str(upload.headers)


@pytest.mark.parametrize("language", LANGUAGES)
def test_a_sandboxs_docker_operations_run_the_command_they_name(
    tmp_path: Path, language: str
) -> None:
    sandbox = f"{TEAM}/containers/{SANDBOX_ID}"
    ended: dict[str, object] = process_record()
    with running_fake_api() as api:
        serve_sandbox(api, sandbox)

        @api.route("POST", f"{sandbox}/processes")
        def start(request: ApiRequest) -> Reply:
            ended["exit_code"] = int(len(api.calls("POST", f"{sandbox}/processes")) == 1)
            return json_reply(ended)

        api.route("GET", f"{sandbox}/processes/p")(lambda request: json_reply(ended))
        api.route("GET", f"{sandbox}/files/content")(lambda request: (200, {}, COMPOSE_FILE))
        laptop: list[str] = [*LANGUAGES[language]["laptop"], "docker", SANDBOX_ID]
        services = json.loads(run(api, SUITE / language, tmp_path, *laptop))
    started = [request.json() for request in api.calls("POST", f"{sandbox}/processes")]
    commands = [
        " ".join([start["cwd"], shlex.join(start["args"]), *([str(env)] if env else [])])
        for start in started
        for env in [start.get("env")]
    ]
    assert commands == SANDBOX_COMMANDS.strip().splitlines()
    assert sorted(services) == ["db", "web"]
    read = [request.query["path"] for request in api.calls("GET", f"{sandbox}/files/content")]
    assert read == [["/workspace/docker-compose.yml"], ["/srv/dev.yml"]]


@pytest.mark.parametrize("language", LANGUAGES)
def test_a_sandbox_says_at_once_why_it_cannot_do_something(tmp_path: Path, language: str) -> None:
    sandbox, stopped = f"{TEAM}/containers/{SANDBOX_ID}", f"{TEAM}/containers/{STOPPED_ID}"
    with running_fake_api() as api:
        serve_sandbox(api, sandbox)

        @api.route("POST", f"{sandbox}/processes")
        def start(request: ApiRequest) -> Reply:
            if request.json()["args"][0] == "docker":
                return error_reply("invalid_request", "no docker in this image", 400)
            return json_reply(process_record(running=True, exit_code=None))

        api.route("GET", f"{sandbox}/processes/p")(lambda request: json_reply(process_record()))
        api.route("GET", f"{sandbox}/files/content")(
            lambda request: error_reply("payload_too_large", "larger than 67108864 bytes", 413)
        )
        api.route("POST", f"{stopped}/connect")(
            lambda request: error_reply("conflict", "the container has stopped", 409)
        )
        gone: Json = container_record(
            STOPPED_ID, SANDBOX_ID, "stopped", name="scratch", kind="sandbox", keep_warm_seconds=600
        )
        api.route("GET", stopped)(
            lambda request: json_reply({**gone, "exit_message": "the disk is full"})
        )
        laptop: list[str] = [*LANGUAGES[language]["laptop"], "refusals", SANDBOX_ID, STOPPED_ID]
        seen = json.loads(run(api, SUITE / language, tmp_path, *laptop))
    assert seen["ended"] == [0, 0, 0]
    assert len(api.calls("GET", f"{sandbox}/processes/p")) == 1
    assert seen["refused"] == ["payload_too_large", "payload_too_large"]
    assert not api.calls("PUT", f"{sandbox}/files/content")
    uploaded, downloaded, docker, connected = seen["said"]
    for told in uploaded, downloaded:
        assert "models/model.pt" in told
        assert "64 MiB" in told
        assert "in a volume" in told
    assert "67108865 bytes" in uploaded
    assert "no docker in this image" in docker
    assert len(api.calls("POST", f"{sandbox}/processes")) == 2
    assert "the disk is full" in connected


@pytest.mark.parametrize("language", LANGUAGES)
def test_saving_a_sandbox_ends_with_what_was_saved_or_why_it_was_not(
    tmp_path: Path, language: str
) -> None:
    sandbox = f"{TEAM}/containers/{SANDBOX_ID}"
    saved = {"snapshots": SAVED_ID, "filesystem-images": f"img_{'0' * 24}"}
    with running_fake_api() as api:
        serve_sandbox(api, sandbox)

        def serve(started: str, read: str, pending: Json, done: Json, failed: Json) -> None:
            def start(_: ApiRequest) -> Reply:
                again = len(api.calls("POST", f"{sandbox}/{started}")) > 1
                return json_reply({**pending, "id": FAILED_ID if again else SAVED_ID}, 201)

            @api.route("GET", f"{TEAM}/{read}/{SAVED_ID}")
            def finish(_: ApiRequest) -> Reply:
                waits = len(api.calls("GET", f"{TEAM}/{read}/{SAVED_ID}")) < 2
                return json_reply({**pending, **({} if waits else done), "id": SAVED_ID})

            api.route("POST", f"{sandbox}/{started}")(start)
            api.route("GET", f"{TEAM}/{read}/{FAILED_ID}")(
                lambda request: json_reply({**pending, **failed, "id": FAILED_ID})
            )

        snapshot: Json = {
            "container_id": SANDBOX_ID,
            "release_id": SANDBOX_ID,
            "state": "pending",
            "created_at": "2026-01-02T03:04:05Z",
        }
        full: Json = {"state": "failed", "failure": "the disk is full"}
        serve("snapshots", "memory-snapshots", snapshot, {"state": "available"}, full)
        published: Json = {"state": "published", "image_id": saved["filesystem-images"]}
        serve("filesystem-images", "filesystem-images", {"state": "publishing"}, published, full)
        laptop: list[str] = [*LANGUAGES[language]["laptop"], "saves", SANDBOX_ID]
        seen = json.loads(run(api, SUITE / language, tmp_path, *laptop))
    assert seen["saved"] == list(saved.values())
    assert seen["refused"] == ["conflict", "conflict"]
    snapshot_said, image_said = seen["said"]
    assert "the snapshot failed: the disk is full" in snapshot_said
    assert "publishing the filesystem failed: the disk is full" in image_said


@pytest.mark.parametrize("ending", ["accepted", "refused"])
@pytest.mark.parametrize("language", LANGUAGES)
def test_a_followed_container_outlives_a_change_that_cannot_be_synced_unless_it_is_the_last(
    tmp_path: Path, language: str, ending: str
) -> None:
    container = f"{TEAM}/containers/{SANDBOX_ID}"
    directory = tmp_path / "source"
    directory.mkdir()
    ended, arrived = threading.Event(), threading.Semaphore(0)

    def record(_: ApiRequest) -> Reply:
        state = "stopped" if ended.is_set() else "ready"
        return json_reply(container_record(SANDBOX_ID, SANDBOX_ID, state, exit_code=0))

    def output(_: ApiRequest) -> Reply:
        ended.wait(PROGRAM_LIMIT)
        return 200, {"Content-Type": "application/x-ndjson"}, b""

    def put(request: ApiRequest) -> Reply:
        if request.body == b"refused":
            return error_reply("payload_too_large", "the file is too large", 413)
        arrived.release()
        return 204, {}, b""

    with running_fake_api() as api:
        api.route("GET", container)(record)
        api.route("GET", f"{container}/output")(output)
        api.route("PUT", f"{container}/files/content")(put)
        (directory / "file").write_text("first")
        command: list[str] = [*LANGUAGES[language]["laptop"], "synced", SANDBOX_ID, str(directory)]
        with subprocess.Popen(
            command,
            cwd=SUITE / language,
            env=environment(api, tmp_path),
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        ) as program:
            limit = threading.Timer(PROGRAM_LIMIT, program.kill)
            limit.start()
            assert program.stderr is not None
            assert arrived.acquire(timeout=PROGRAM_LIMIT)
            (directory / "file").write_text("refused")
            assert any("not synced" in line for line in program.stderr)
            (directory / "file").write_text("accepted")
            assert arrived.acquire(timeout=PROGRAM_LIMIT)
            if ending == "refused":
                (directory / "file").write_text("refused")
                assert any("not synced" in line for line in program.stderr)
            ended.set()
            stdout, stderr = program.communicate()
            limit.cancel()
    assert program.returncode == 0, stderr
    assert json.loads(stdout.splitlines()[-1]) is (ending == "accepted")


def standard_object(name: str) -> Json:
    described: Json = NAMES["objects"][name]
    base = standard_object(described["extends"]) if "extends" in described else {}
    return {
        "new": [*base.get("new", []), *described.get("new", [])],
        "fields": [*base.get("fields", []), *described.get("fields", [])],
        "methods": base.get("methods", {}) | described.get("methods", {}),
    }


def surface(names: Json) -> Surface:
    found: Surface = dict.fromkeys([*names["constants"], *names["aliases"]])
    found |= names["functions"]
    for name, values in (names["enums"] | names["errors"]).items():
        found |= dict.fromkeys([name, *(f"{name}.{value or repr(value)}" for value in values)])
    for name, described in names["objects"].items():
        found[name] = described.get("new", [])
        found |= dict.fromkeys(f"{name}.{field}" for field in described.get("fields", []))
        found |= {f"{name}.{method}": args for method, args in described.get("methods", {}).items()}
    for path, args in found.items():
        for group in [arg for arg in args or [] if arg.startswith("...")]:
            at = (args := found[path] or []).index(group)
            found[path] = [*args[:at], *NAMES["groups"][group[3:]], *args[at + 1 :]]
    return found


def paths(names: Surface) -> set[str]:
    taken = (f"{path}.{arg.strip('*?')}" for path, args in names.items() for arg in args or [])
    return {*names, *taken} - {f"{path}." for path in names}


def is_named(path: str, pattern: str) -> bool:
    parts, wanted = path.split("."), pattern.replace("?", "[?]").split(".")
    return len(parts) >= len(wanted) and all(map(fnmatchcase, parts, wanted))


def misnamed_arguments(
    want: list[str], got: list[str], optional: bool
) -> Iterator[tuple[str, str]]:
    wanted = {arg.strip("*?"): arg for arg in want}
    positional = got[: got.index("*") if "*" in got else None]
    given = [arg.strip("?") for arg in positional if arg.strip("?") in wanted]
    if given != (ordered := [arg for arg in wanted if arg in given]):
        yield "", f"takes {', '.join(given)} in this order; want {', '.join(ordered)}"
    for arg in got:
        name = arg.strip("*?")
        if name not in wanted or arg == wanted[name]:
            continue
        if arg.startswith("*") != wanted[name].startswith("*"):
            yield name, f"takes {arg}; want {wanted[name]}"
        elif optional:
            yield f"{name}?", f"{name} {'must be given' if arg.endswith('?') else 'is optional'}"


def misnamed(language: str, found: Json) -> Iterator[str]:
    want = surface(NAMES | {"objects": {name: standard_object(name) for name in NAMES["objects"]}})
    got = surface(found)
    for name, described in found["objects"].items():
        for read in described.get("reads", []):
            got[f"{name}.{read}"] = want.get(f"{name}.{read}")
    only: Json = NAMES["only"][language]
    had, missing = paths(got), paths(want) - paths(got)
    used: set[str] = set()

    def allowed(path: str) -> bool:
        matching = {pattern for pattern in only if is_named(path, pattern)}
        used.update(matching)
        name, _, member = path.partition(".")
        makers = NAMES["objects"].get(name, {}).get("made_by", [])
        return bool(matching) or any(f"{maker}.{member}" in had for maker in makers)

    extra = {path for path in had - paths(want) if not allowed(path)}
    lines = {path: list[str]() for path in ("", *sorted(want | got))}
    for told, names in (("lacks", missing), ("must not have", extra)):
        by_owner: dict[str, list[str]] = {}
        for path in sorted(names):
            owner, _, name = path.rpartition(".")
            if names.isdisjoint({owner, path.partition(".")[0]} - {path}):
                by_owner.setdefault(owner, []).append(name)
        for owner, members in by_owner.items():
            lines[owner].append(f"{told} {', '.join(members)}")
    for path in want.keys() & got.keys():
        wanted, given = want[path], got[path]
        if wanted is None or given is None:
            if "." in path and wanted is not given:
                kinds = ("a field", "a method")
                kinds = kinds if wanted is None else kinds[::-1]
                lines[path].append(f"must be {kinds[0]}, not {kinds[1]}")
            continue
        for name, difference in misnamed_arguments(wanted, given, found.get("optional", True)):
            if not allowed(f"{path}.{name}"):
                lines[path].append(difference)
    for name, target in NAMES["aliases"].items():
        if found["aliases"].get(name) != target:
            lines[name].append(f"must be another name for {target}")
    for path, differing in lines.items():
        if differing:
            yield f"{path or language}: {'; '.join(differing)}"
    yield from found.get("problems", [])
    yield from (f"only.{language}: {name} names nothing" for name in only if name not in used)


@pytest.mark.parametrize("language", LANGUAGES)
def test_every_sdk_has_the_same_names(language: str) -> None:
    read = subprocess.run(
        LANGUAGES[language]["names"],
        cwd=SUITE / language,
        env={**os.environ, "PATH": SEARCHED},
        capture_output=True,
        text=True,
    )
    assert read.returncode == 0, read.stderr
    differing = list(misnamed(language, json.loads(read.stdout)))
    assert not differing, f"the {language} SDK against names.json:\n" + "\n".join(differing)
