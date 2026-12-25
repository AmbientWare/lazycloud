"""Every language's app deploys as the same requests to the API."""

from __future__ import annotations

import hashlib
import io
import json
import os
import subprocess
import sys
import zipfile
from collections.abc import Iterator
from contextlib import contextmanager
from pathlib import Path
from typing import Any

import pytest

from tests.api_server import (
    TEAM,
    TOKEN,
    WORKSPACE,
    ApiRequest,
    FakeApi,
    Reply,
    json_reply,
    running_fake_api,
    serve_deployment,
)
from tests.databases_api import serve_databases
from tests.records import image_record

SUITE = Path(__file__).parent
LANGUAGES: dict[str, Any] = json.loads((SUITE / "languages.json").read_text())
REFERENCE = "python"
Json = dict[str, Any]
ABSENT = object()
ELF_MACHINES = {"amd64": 62, "arm64": 183}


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


def deploy(language: str, target: str, home: Path) -> list[ApiRequest]:
    """Deploy the language's app with the CLI and return what it asked the API for."""
    inherited = {k: v for k, v in os.environ.items() if not k.startswith(("LAZYCLOUD_", "AWS_"))}
    with running_platform() as api:
        done = subprocess.run(
            ["lazycloud", "deploy", LANGUAGES[language][target]],
            cwd=SUITE / language,
            env={
                **inherited,
                # The CLI of this environment, not of another installation.
                "PATH": os.pathsep.join([str(Path(sys.executable).parent), os.environ["PATH"]]),
                "LAZYCLOUD_HOME": str(home),
                "LAZYCLOUD_ENDPOINT": api.url,
                "LAZYCLOUD_TOKEN": TOKEN,
                "LAZYCLOUD_WORKSPACE": WORKSPACE,
            },
            capture_output=True,
            text=True,
        )
    assert done.returncode == 0, f"{language} did not deploy:\n{done.stdout}\n{done.stderr}"
    return api.requests


def asked_for(requests: list[ApiRequest]) -> dict[str, Json]:
    """What a deploy sent, by the name of the thing each part is about."""
    asked: dict[str, Json] = {}
    images: dict[str, Json] = {}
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
                for spec in body.pop("workloads"):
                    built = spec["image"].pop("image_id")
                    spec["image"] = images.get(built, {"image_id": built})
                    asked[f"{spec['kind']} {spec['name']}"] = spec
                asked[f"app {app}"] = body
            case _:
                pass
    return asked


def neutral(spec: Json) -> Json:
    """A workload without what each language says its own way."""
    kept = {k: v for k, v in spec.items() if k not in ("runtime", "handler", "source")}
    if image := kept.get("image"):
        kept["image"] = {
            k: v for k, v in image.items() if k not in ("python_version", "python_packages")
        }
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
    """A JSON Schema without titles, references and null alternatives."""
    node = {key: value for key, value in schema.items() if key != "title"}
    defs = node.pop("$defs", defs)
    if "$ref" in node:
        name = node.pop("$ref").rsplit("/", 1)[1]
        return plain({**defs[name], **node}, defs)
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
            yield f"{where}: {sent}; {REFERENCE} sends {expected}"
        case _:
            pass


@pytest.mark.parametrize("target", ["app", "options"])
@pytest.mark.parametrize("language", [name for name in LANGUAGES if name != REFERENCE])
def test_every_language_deploys_the_same_workloads(
    tmp_path: Path, language: str, target: str
) -> None:
    want, got = (
        {name: neutral(spec) for name, spec in asked_for(deploy(side, target, tmp_path)).items()}
        for side in (REFERENCE, language)
    )
    found = list(differences(want, got))
    assert not found, f"{language} asks for something else:\n" + "\n".join(found)


@pytest.mark.parametrize("language", [name for name in LANGUAGES if "program" in LANGUAGES[name]])
def test_a_workloads_source_holds_its_program_for_its_images_architecture(
    tmp_path: Path, language: str
) -> None:
    requests = deploy(language, "options", tmp_path)
    uploads = {r.path.rsplit("/", 1)[1]: r.body for r in requests if r.method == "PUT"}
    path = LANGUAGES[language]["program"]
    architectures: set[str] = set()
    for name, spec in asked_for(requests).items():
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
