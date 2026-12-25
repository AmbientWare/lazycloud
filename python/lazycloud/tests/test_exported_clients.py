"""One app written in each language, exported to each language and called there."""

from __future__ import annotations

import importlib
import json
import subprocess
import sys
from datetime import UTC, date, datetime
from pathlib import Path
from typing import Any

import pytest

from tests.api_server import TEAM, TOKEN, FakeApi, Reply, json_reply, serve_deployment
from tests.cli import invoke_cli, invoke_json
from tests.project import write_files
from tests.records import NOW, ndjson, record_id, task_record, workload_record

pytestmark = pytest.mark.usefixtures("isolated_imports")

REPOSITORY = Path(__file__).parents[3]
WORKLOADS = f"{TEAM}/apps/reports/workloads"

PYTHON_APP = '''\
from datetime import date, datetime
from typing import Literal
from uuid import UUID

from lazycloud import App
from pydantic import BaseModel, Field

app = App("reports")


class Sale(BaseModel):
    region_name: str = Field(alias="regionName")
    amount: int
    sold_at: datetime | None = None
    tags: list[str] = []


class Branch(BaseModel):
    """A region and those within it."""

    name: str
    branches: list["Branch"] = []


class Summary(BaseModel):
    id: UUID
    created_at: datetime
    day: date
    totals: dict[str, int]
    tree: Branch
    best: Sale | None


class Score(BaseModel):
    label: str
    confidence: float


@app.function()
def build_summary(
    sales: list[Sale],
    scale: int = 2,
    region: Literal["east", "west"] | None = None,
    day: date | None = None,
    *,
    title: str,
) -> Summary: ...


@app.function()
def total(*amounts: int) -> int: ...


@app.endpoint()
def score_text(text: str, threshold: float = 0.5) -> Score: ...


@app.endpoint()
def thumbnail(width: int) -> bytes: ...


@app.asgi(name="shop")
def shop(): ...
'''

GO_APP = """\
package main

import (
	"context"
	"net/http"
	"time"
	"uuid"

	lazycloud "github.com/AmbientWare/lazycloud-go"
)

type Sale struct {
	RegionName string     `json:"regionName"`
	Amount     int        `json:"amount"`
	SoldAt     *time.Time `json:"sold_at"`
	Tags       []string   `json:"tags,omitempty"`
}

type Branch struct {
	Name     string   `json:"name"`
	Branches []Branch `json:"branches,omitempty"`
}

type Summary struct {
	ID        uuid.UUID      `json:"id"`
	CreatedAt time.Time      `json:"created_at"`
	Day       string         `json:"day" schema:"format=date"`
	Totals    map[string]int `json:"totals"`
	Tree      Branch         `json:"tree"`
	Best      *Sale          `json:"best"`
}

type SummaryInput struct {
	Sales  []Sale  `json:"sales"`
	Scale  int     `json:"scale" default:"2"`
	Region *string `json:"region" schema:"enum=east|west"`
	Day    *string `json:"day" schema:"format=date"`
	Title  string  `json:"title"`
}

func summarize(context.Context, SummaryInput) (Summary, error) { return Summary{}, nil }

type Score struct {
	Label      string  `json:"label"`
	Confidence float64 `json:"confidence"`
}

type ScoreInput struct {
	Text      string  `json:"text"`
	Threshold float64 `json:"threshold" default:"0.5"`
}

func score(context.Context, ScoreInput) (Score, error) { return Score{}, nil }

type ThumbnailInput struct {
	Width int `json:"width"`
}

func thumbnail(context.Context, ThumbnailInput) ([]byte, error) { return nil, nil }

func main() {
	app := lazycloud.NewApp("reports")
	app.Function("build_summary", summarize)
	app.Endpoint("score_text", score)
	app.Endpoint("thumbnail", thumbnail)
	app.Web("shop", http.NotFoundHandler())
	lazycloud.Main(nil, app)
}
"""

GO_CALLER = """\
package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"time"

	lazycloud "github.com/AmbientWare/lazycloud-go"

	"example.com/caller/lazycloudclients/reports"
)

func check(err error) {
	if err != nil {
		panic(err)
	}
}

func main() {
	ctx := context.Background()
	when := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	sale := reports.Sale{RegionName: "east", Amount: 3, SoldAt: &lazycloud.DateTime{Time: when}}
	summary, err := reports.BuildSummary.Remote(ctx, reports.BuildSummaryInput{
		Sales:  []reports.Sale{sale},
		Region: new(reports.BuildSummaryRegionEast),
		Day:    &lazycloud.Date{Time: when},
		Title:  "January",
	})
	check(err)
	text := reports.ScoreTextInput{Text: "buy now", Threshold: new(0.7)}
	score, err := reports.ScoreText.Request(ctx, text)
	check(err)
	image, err := reports.Thumbnail.Request(ctx, reports.ThumbnailInput{Width: 10})
	check(err)
	wanted := reports.ShopGetItemInput{ItemID: "a/b", Tags: []string{"x", "y"}}
	item, err := reports.Shop.GetItem(ctx, wanted)
	check(err)
	id, err := reports.Shop.CreateItem(ctx, reports.ShopCreateItemInput{Body: item})
	check(err)
	_, err = reports.Shop.GetItem(ctx, reports.ShopGetItemInput{ItemID: "gone"})
	refused, _ := errors.AsType[*lazycloud.APIError](err)
	check(json.NewEncoder(os.Stdout).Encode(map[string]any{
		"totals": summary.Totals, "year": summary.CreatedAt.Year(), "day": summary.Day,
		"branch": summary.Tree.Branches[0].Name, "best": summary.Best, "id": summary.ID,
		"score": score.Confidence, "image": string(image), "created": id,
		"refused": refused.StatusCode,
	}))
}
"""

ITEM = {"$ref": "#/components/schemas/Item"}
SHOP: dict[str, Any] = {
    "openapi": "3.1.0",
    "info": {"title": "shop", "version": "1"},
    "paths": {
        "/items/{item_id}": {
            "get": {
                "operationId": "get_item",
                "parameters": [
                    {
                        "name": "item_id",
                        "in": "path",
                        "required": True,
                        "schema": {"type": "string"},
                    },
                    {
                        "name": "tags",
                        "in": "query",
                        "schema": {"type": "array", "items": {"type": "string"}},
                    },
                ],
                "responses": {"200": {"content": {"application/json": {"schema": ITEM}}}},
            }
        },
        "/items": {
            "post": {
                "operationId": "create_item",
                "requestBody": {
                    "required": True,
                    "content": {"application/json": {"schema": ITEM}},
                },
                "responses": {
                    "201": {"content": {"application/json": {"schema": {"type": "integer"}}}}
                },
            }
        },
    },
    "components": {
        "schemas": {
            "Item": {
                "type": "object",
                "required": ["name"],
                "properties": {
                    "name": {"type": "string"},
                    "size": {"anyOf": [{"type": "integer"}, {"type": "string"}]},
                },
            }
        }
    },
}

SUMMARY: dict[str, Any] = {
    "id": "0192f0a0-0000-7000-8000-000000000001",
    # Python writes a time that names no zone without an offset.
    "created_at": "2026-01-02T03:04:05.5",
    "day": "2026-01-02",
    "totals": {"east": 3},
    "tree": {"name": "all", "branches": [{"name": "east", "branches": []}]},
    "best": None,
}


def _write_program(directory: Path, language: str) -> str:
    """Write the app in `language` and return the reference that deploys it."""
    if language == "python":
        write_files(directory, {"reports.py": PYTHON_APP})
        return "reports"
    write_files(directory, {"main.go": GO_APP, "go.mod": "module example.com/reports\n\ngo 1.27\n"})
    _write_go_workspace(directory)
    return "."


def _write_go_workspace(directory: Path) -> None:
    """Build the module in `directory` with this repository's Go SDK."""
    go = _directive(REPOSITORY / "go" / "go.mod", "go")
    toolchain = _directive(REPOSITORY / "go.mod", "toolchain")
    work = f"{go}\n\n{toolchain}\n\nuse (\n\t.\n\t{REPOSITORY / 'go'}\n)\n"
    (directory / "go.work").write_text(work, encoding="utf-8")


def _directive(module: Path, name: str) -> str:
    lines = module.read_text(encoding="utf-8").splitlines()
    return next(line for line in lines if line.startswith(f"{name} "))


def _go(directory: Path, *arguments: str) -> str:
    finished = subprocess.run(
        ["go", *arguments], cwd=directory, capture_output=True, encoding="utf-8", check=False
    )
    assert finished.returncode == 0, finished.stderr
    return finished.stdout


def _deploy(api: FakeApi, directory: Path, language: str, monkeypatch: pytest.MonkeyPatch) -> None:
    """Deploy the app with the CLI and serve it as deployed from then on."""
    project = directory / "program"
    project.mkdir()
    monkeypatch.chdir(project)
    serve_deployment(api, set())
    deployed = invoke_cli("deploy", _write_program(project, language))
    assert deployed.exit_code == 0, deployed.output
    (request,) = api.calls("POST", f"{TEAM}/apps/reports/deployments")
    _serve_deployed(api, request.json()["workloads"])
    api.route("GET", "/edge/shop/openapi.json")(lambda _: json_reply(SHOP))
    api.requests.clear()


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


def _answer_calls(api: FakeApi) -> None:
    task = record_id(201)
    done: dict[str, object] = {"task": task_record(task, "succeeded"), "result": {"value": SUMMARY}}
    stream: Reply = (
        200,
        {"Content-Type": "application/x-ndjson"},
        ndjson({"task": task_record(task)}, done),
    )
    api.route("POST", f"{WORKLOADS}/function/build_summary/run")(lambda _: stream)
    api.route("POST", "/edge/score_text")(
        lambda _: json_reply({"label": "spam", "confidence": 0.9})
    )
    api.route("POST", "/edge/thumbnail")(lambda _: (200, {"Content-Type": "image/png"}, b"\x89PNG"))
    api.route("GET", "/edge/shop/items/a%2Fb")(lambda _: json_reply({"name": "lamp", "size": "L"}))
    api.route("POST", "/edge/shop/items")(lambda _: json_reply(41, 201))


def _assert_calls_arrived(api: FakeApi, *, omitted: dict[str, object]) -> None:
    """Every language sends the same call; `omitted` are the defaults it sends too."""

    def by_name(sent: dict[str, Any], *names: str) -> dict[str, Any]:
        return dict(zip(names, sent["args"], strict=False)) | sent["kwargs"]

    (run,) = api.calls("POST", f"{WORKLOADS}/function/build_summary/run")
    given = by_name(run.json()["input"]["value"], "sales", "scale", "region", "day")
    (sale,) = given.pop("sales")
    assert datetime.fromisoformat(sale.pop("sold_at")) == datetime(2026, 1, 2, 3, 4, 5, tzinfo=UTC)
    assert {"tags": [], **sale} == {"regionName": "east", "amount": 3, "tags": []}
    assert given == {"region": "east", "day": "2026-01-02", "title": "January", **omitted}
    (scored,) = api.calls("POST", "/edge/score_text")
    assert by_name(scored.json(), "text", "threshold") == {"text": "buy now", "threshold": 0.7}
    (shown,) = api.calls("GET", "/edge/shop/items/a%2Fb")
    assert shown.query == {"tags": ["x", "y"]}
    (created,) = api.calls("POST", "/edge/shop/items")
    assert created.json() == {"name": "lamp", "size": "L"}
    for path in ("score_text", "thumbnail", "shop/items"):
        (request,) = api.calls("POST", f"/edge/{path}")
        assert request.headers["authorization"] == f"Bearer {TOKEN}"


@pytest.mark.parametrize("language", ["python", "go"])
def test_a_go_program_calls_an_app_written_in_any_language_through_its_exported_package(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi, language: str
) -> None:
    _deploy(fake_api, tmp_path, language, monkeypatch)
    caller = tmp_path / "caller"
    caller.mkdir()
    monkeypatch.chdir(caller)

    exported = invoke_json("app", "export", "reports", "--language", "go")

    assert exported["package"] == "reports"
    assert list(exported["skipped"]) == (["function:total"] if language == "python" else [])
    write_files(caller, {"main.go": GO_CALLER, "go.mod": "module example.com/caller\n\ngo 1.27\n"})
    _write_go_workspace(caller)
    _answer_calls(fake_api)
    _go(caller, "vet", "./...")
    assert json.loads(_go(caller, "run", ".")) == {
        "totals": {"east": 3},
        "year": 2026,
        "day": "2026-01-02",
        "branch": "east",
        "best": None,
        "id": SUMMARY["id"],
        "score": 0.9,
        "image": "\ufffdPNG",
        "created": 41,
        "refused": 404,
    }
    _assert_calls_arrived(fake_api, omitted={})


@pytest.mark.parametrize("language", ["python", "go"])
def test_a_python_program_calls_an_app_written_in_any_language_through_its_exported_package(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi, language: str
) -> None:
    _deploy(fake_api, tmp_path, language, monkeypatch)
    monkeypatch.chdir(tmp_path)

    invoke_json("app", "export", "reports")

    sys.path.insert(0, str(tmp_path))
    reports = importlib.import_module("lazycloud_clients.reports")
    _answer_calls(fake_api)
    when = datetime(2026, 1, 2, 3, 4, 5, tzinfo=UTC)
    sale = reports.build_summary.Sale(regionName="east", amount=3, sold_at=when)
    summary = reports.build_summary.remote(
        [sale], region="east", day=date(2026, 1, 2), title="January"
    )
    assert (summary.totals, summary.tree.branches[0].name) == ({"east": 3}, "east")
    assert (summary.created_at.year, summary.day, summary.best) == (2026, date(2026, 1, 2), None)
    assert reports.score_text.request("buy now", threshold=0.7).confidence == 0.9
    assert reports.thumbnail.request(10) == b"\x89PNG"
    item = reports.shop.get_item(item_id="a/b", tags=["x", "y"])
    assert reports.shop.create_item(body=item) == 41
    _assert_calls_arrived(fake_api, omitted={"scale": 2})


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
    # Any JSON value: a type made of itself that is no object.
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
    # A result's type is also called Odd.
    names = ("list", "odd", "get-url", "get_url")
    _serve_deployed(fake_api, [_awkward_function(name) for name in names])
    monkeypatch.chdir(tmp_path)

    invoke_json("app", "export", "reports")
    invoke_json("app", "export", "reports", "--language", "go")

    write_files(tmp_path, {"go.mod": "module example.com/caller\n\ngo 1.27\n"})
    _write_go_workspace(tmp_path)
    _go(tmp_path, "vet", "./...")
    sys.path.insert(0, str(tmp_path))
    reports = importlib.import_module("lazycloud_clients.reports")
    odd = reports.odd.Odd(userID=1, user_id=2)
    assert odd.model_dump(by_alias=True)["userID"] == 1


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
