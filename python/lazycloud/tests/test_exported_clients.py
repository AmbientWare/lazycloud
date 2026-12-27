from __future__ import annotations

import importlib
import json
import re
import subprocess
import sys
from pathlib import Path
from typing import Any

import pytest

from tests.api_server import TEAM, FakeApi, json_reply
from tests.cli import invoke_cli, invoke_json
from tests.project import use_go_sdk, write_files
from tests.records import NOW, record_id, workload_record

pytestmark = pytest.mark.usefixtures("isolated_imports")

WORKLOADS = f"{TEAM}/apps/reports/workloads"
GO_NAMES = Path(__file__).parents[3] / "contracts" / "go-names.json"

PYTHON_CALLER = """\
from lazycloud_clients import reports

user: int = reports.odd.remote(value=None).user_id
"""


def _go(directory: Path, *arguments: str) -> str:
    finished = subprocess.run(
        ["go", *arguments], cwd=directory, capture_output=True, encoding="utf-8", check=False
    )
    assert finished.returncode == 0, finished.stderr
    return finished.stdout


def _serve_deployed(api: FakeApi, specs: list[dict[str, Any]]) -> None:
    details: dict[str, dict[str, Any]] = {}
    for index, spec in enumerate(specs, start=1):
        name, release = spec["name"], record_id(100 + index)
        details[name] = {
            "workload": workload_record(
                record_id(index), name, kind=spec["kind"], release_id=release
            ),
            "release": {
                "id": release,
                "name": name,
                "version": 1,
                "created_at": NOW,
                "spec": spec,
            },
        }
        if spec["kind"] != "function":
            url = f"{api.url}/edge/{name}"
            details[name]["http"] = {
                "url": url,
                "version_url": f"{url}-v1",
                "release_url": f"{url}-r",
                "invoke_path": f"/i/{name}",
            }
    api.route("GET", f"{TEAM}/workloads")(
        lambda _: json_reply({"workloads": [item["workload"] for item in details.values()]})
    )
    api.route("GET", f"{WORKLOADS}/[^/]+/[^/]+")(
        lambda request: json_reply(details[request.path.rsplit("/", 1)[1]])
    )


AWKWARD: tuple[tuple[str, dict[str, Any], Any], ...] = (
    ("class", {"type": "string"}, "a`b\n"),
    ("list", {"type": "array", "items": {"$ref": "#/$defs/Odd"}}, []),
    ("self", {"$ref": "#/$defs/Odd"}, {"userID": 1, "user_id": 2}),
    ("since", {"type": "string", "format": "date-time"}, "2026-01-02T03:04:05Z"),
    ("level", {"enum": [-1, 0, 1]}, 0),
    ("mode", {"enum": ["", "a-b", "a_b", None]}, None),
    ("mixed", {"enum": ["a", 1]}, 1),
    ("value", {"$ref": "#/$defs/Json"}, None),
)
DEFINITIONS: dict[str, Any] = {
    "Json": {"anyOf": [{"type": "array", "items": {"$ref": "#/$defs/Json"}}, {"type": "null"}]},
    "Quoted": {"type": "object", "properties": {"it's, `odd`": {"type": "string"}}},
    "Odd": {
        "type": "object",
        "additionalProperties": {"type": "integer"},
        "required": ["userID", "user_id"],
        "properties": {
            "userID": {"type": "integer"},
            "user_id": {"type": "integer"},
            "model_config": {"type": "string", "default": 'it\'s, "quoted"'},
            "str": {"type": "string", "default": ""},
            "a name": {"type": "string"},
            "quoted": {"$ref": "#/$defs/Quoted"},
            "others": {"$ref": "#/$defs/Json"},
            "pair": {"type": "array", "prefixItems": [{"type": "integer"}, {"type": "string"}]},
        },
    },
}


def _awkward_function(name: str) -> dict[str, Any]:
    parameters: list[dict[str, Any]] = [
        {
            "name": parameter,
            "json_schema": {**schema, "$defs": DEFINITIONS},
            "required": False,
            "default": default,
            "kind": "either",
        }
        for parameter, schema, default in AWKWARD
    ]
    returns: dict[str, Any] = {"$ref": "#/$defs/Odd", "$defs": DEFINITIONS}
    return {
        "kind": "function",
        "name": name,
        "source": {"sha256": "0" * 64},
        "image": {},
        "resources": {"cpu_millis": 125, "memory_mib": 128},
        "client_contract": {"parameters": parameters, "return_schema": returns},
    }


def test_names_a_language_reserves_or_that_collide_there_still_give_a_package_that_loads(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi
) -> None:
    names = ("list", "odd", "get-url", "get_url")
    _serve_deployed(fake_api, [_awkward_function(name) for name in names])
    monkeypatch.chdir(tmp_path)

    invoke_json("app", "export", "reports")
    invoke_json("app", "export", "reports", "--language", "go")

    write_files(tmp_path, {"go.mod": "module example.com/caller\n\ngo 1.27\n"})
    use_go_sdk(tmp_path)
    _go(tmp_path, "vet", "./...")
    sys.path.insert(0, str(tmp_path))
    reports = importlib.import_module("lazycloud_clients.reports")
    odd = reports.odd.Odd(userID=1, user_id=2)
    assert odd.model_dump(by_alias=True)["userID"] == 1
    write_files(tmp_path, {"caller.py": PYTHON_CALLER})
    checked = subprocess.run(
        [sys.executable, "-m", "basedpyright", "--level", "error", "caller.py"],
        cwd=tmp_path,
        capture_output=True,
        encoding="utf-8",
        check=False,
    )
    assert checked.returncode == 0, checked.stdout


def test_a_go_package_names_parameters_as_the_dashboard_shows_them(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi
) -> None:
    names: dict[str, str] = json.loads(GO_NAMES.read_text(encoding="utf-8"))
    function = _awkward_function("odd")
    text: dict[str, Any] = {
        "json_schema": {"type": "string"},
        "required": True,
        "kind": "either",
    }
    function["client_contract"] = {
        "parameters": [{"name": name, **text} for name in names],
        "return_schema": {"type": "null"},
    }
    _serve_deployed(fake_api, [function])
    monkeypatch.chdir(tmp_path)

    invoke_json("app", "export", "reports", "--language", "go")

    source = (tmp_path / "lazycloudclients/reports/reports.go").read_text(encoding="utf-8")
    fields = re.findall(r'^\t(\S+) +string +`json:"([^"]+)"`$', source, re.MULTILINE)
    assert {name: go_name for go_name, name in fields} == names


def test_an_export_never_writes_one_language_over_the_packages_of_another(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi
) -> None:
    _serve_deployed(fake_api, [_awkward_function("odd")])
    monkeypatch.chdir(tmp_path)
    invoke_json("app", "export", "reports", "--output", "clients")
    lock = (tmp_path / "clients" / "lazycloud-clients.lock.json").read_bytes()

    refused = invoke_cli("app", "export", "reports", "--language", "go", "--output", "clients")

    assert refused.exit_code != 0
    assert (tmp_path / "clients" / "lazycloud-clients.lock.json").read_bytes() == lock
