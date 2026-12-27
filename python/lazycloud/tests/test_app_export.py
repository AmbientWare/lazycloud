from __future__ import annotations

import importlib
import inspect
import json
import sys
from collections.abc import Callable, Mapping
from pathlib import Path
from typing import Any

import pytest
from lazycloud._shared.deployments import DeploymentKind
from lazycloud.client_contracts import build_client_contract
from lazycloud.client_export import ClientGenerationError, OpenApiSources, write_client_package
from lazycloud.exceptions import HttpApiError, RemoteTaskError
from pydantic import BaseModel, Field
from typer.testing import Result

from tests.api_server import (
    TOKEN,
    ApiRequest,
    FakeApi,
    Reply,
    error_reply,
    json_reply,
    press_ctrl_c,
)
from tests.cli import invoke_cli
from tests.records import NOW, ndjson, record_id, task_record, workload_record

pytestmark = pytest.mark.usefixtures("isolated_imports")

WORKLOADS = "/v1/workspaces/team/workloads"
APP = "/v1/workspaces/team/apps/reports/workloads"
FUNCTIONS = f"{APP}/function"


class Sale(BaseModel):
    region_name: str = Field(alias="regionName")
    amount: int


class Summary(BaseModel):
    total: int
    regions: list[str]


def summarize_sales(values: list[int], *, scale: int = 1) -> int:
    return sum(values) * scale


def build_summary(sales: list[Sale]) -> Summary:
    return Summary(total=sum(s.amount for s in sales), regions=[s.region_name for s in sales])


def _workload(index: int, name: str, **extra: object) -> dict[str, object]:
    return workload_record(record_id(index), name, release_id=record_id(100 + index), **extra)


def _function(name: str, release_id: str, contract: dict[str, Any] | None) -> dict[str, object]:
    spec: dict[str, object] = {
        "kind": "function",
        "name": name,
        "handler": f"reports:{name}",
        "source": {"sha256": "0" * 64},
        "image": {"python_version": "3.11"},
        "resources": {"cpu_millis": 500, "memory_mib": 1024},
    }
    if contract is not None:
        spec["client_contract"] = contract
    release: dict[str, object] = {
        "id": release_id,
        "name": name,
        "version": 1,
        "created_at": NOW,
        "spec": spec,
    }
    return {"workload": _workload(1, name), "release": release}


def _contract(func: Callable[..., Any]) -> dict[str, Any]:
    contract = build_client_contract(func, kind=DeploymentKind.Function)
    assert contract is not None
    return contract.model_dump(mode="json")


def _serve_app(api: FakeApi, *, contracts: Mapping[str, dict[str, Any] | None]) -> dict[str, str]:
    releases = {name: record_id(100 + index) for index, name in enumerate(contracts, start=1)}
    workloads = [_workload(index, name) for index, name in enumerate(contracts, start=1)]
    gone = [_workload(9, "retired", state="deleted"), _workload(10, "deleted_since_listed")]
    pages: dict[str | None, dict[str, object]] = {
        None: {"workloads": workloads[:1], "next_cursor": "page-2"},
        "page-2": {"workloads": [*workloads[1:], *gone]},
    }

    @api.route("GET", WORKLOADS)
    def listed(request: ApiRequest) -> Reply:
        assert request.query["app"] == ["reports"]
        cursor = request.query.get("cursor", [None])[0]
        return json_reply(pages[cursor])

    @api.route("GET", f"{FUNCTIONS}/[^/]+")
    def function(request: ApiRequest) -> Reply:
        name = request.path.rsplit("/", 1)[1]
        if name not in releases:
            return error_reply("not_found", "not found", 404)
        return json_reply(_function(name, releases[name], contracts[name]))

    return releases


def _export(*args: str) -> Result:
    return invoke_cli("--json", "app", "export", *args)


def _serve_task(
    api: FakeApi, function: str, task_id: str, *, result: object = None, **finished: object
) -> None:
    status = "failed" if "failure" in finished else "succeeded"
    final: dict[str, object] = {"task": task_record(task_id, status, function=function, **finished)}
    if status == "succeeded":
        final["result"] = {"value": result}
    body = ndjson({"task": task_record(task_id, function=function)}, final)
    api.route("POST", f"{FUNCTIONS}/{function}/run")(
        lambda _: (200, {"Content-Type": "application/x-ndjson"}, body)
    )


def _submitted(api: FakeApi, function: str) -> list[Any]:
    return [request.json() for request in api.calls("POST", f"{FUNCTIONS}/{function}/run")]


def test_export_writes_a_typed_package_whose_functions_run_remotely(
    tmp_path: Path, fake_api: FakeApi
) -> None:
    contracts = {
        "summarize_sales": _contract(summarize_sales),
        "build_summary": _contract(build_summary),
    }
    releases = _serve_app(fake_api, contracts=contracts)
    output = tmp_path / "lazycloud_clients"

    result = _export("reports", "-o", str(output))

    assert result.exit_code == 0, result.output
    payload = json.loads(result.stdout)
    version = payload["version"]
    assert payload["package"] == "lazycloud_clients.reports"
    assert payload["path"] == str(output / "reports")
    assert payload["web_without_schema"] == []
    assert payload["resources"] == [
        {"name": n, "kind": "function", "deployment_version": 1, "release_id": releases[n]}
        for n in ("build_summary", "summarize_sales")
    ]
    lock = json.loads((output / "lazycloud-clients.lock.json").read_text())
    assert lock["reports"]["version"] == version
    assert lock["reports"]["workspace"] == "team"
    assert (output / "reports" / f"v_{version}" / "py.typed").is_file()
    generated = "".join(path.read_text() for path in (output / "reports").rglob("*.py"))
    assert "lazycloud._" not in generated

    sys.path.insert(0, str(tmp_path))
    clients = importlib.import_module("lazycloud_clients.reports")
    assert clients.__all__ == ["build_summary", "summarize_sales"]
    signature = inspect.signature(clients.summarize_sales.remote)
    assert str(signature) == "(values: 'list[int]', *, scale: 'int' = 1) -> 'int'"

    _serve_task(fake_api, "summarize_sales", record_id(201), result=12)
    assert clients.summarize_sales.remote([1, 2, 3], scale=2) == 12
    assert _submitted(fake_api, "summarize_sales") == [
        {"input": {"value": {"args": [[1, 2, 3]], "kwargs": {"scale": 2}}}}
    ]

    _serve_task(
        fake_api, "build_summary", record_id(202), result={"total": 7, "regions": ["east", "west"]}
    )
    sale = clients.build_summary.Sale
    summary = clients.build_summary.remote(
        [sale(regionName="east", amount=3), sale(regionName="west", amount=4)]
    )
    assert summary == clients.build_summary.Summary(total=7, regions=["east", "west"])
    sent = _submitted(fake_api, "build_summary")[0]["input"]["value"]
    assert sent == {
        "args": [[{"regionName": "east", "amount": 3}, {"regionName": "west", "amount": 4}]],
        "kwargs": {},
    }

    submitted = iter([record_id(210), record_id(211), record_id(212)])
    for name in ("summarize_sales", "build_summary"):
        fake_api.route("POST", f"{FUNCTIONS}/{name}/tasks")(
            lambda request: json_reply(
                {"tasks": [task_record(next(submitted)) for _ in request.json()["inputs"]]}, 201
            )
        )
    sales = clients.build_summary.spawn([])
    total = clients.summarize_sales.spawn(sales)
    fake_api.route("GET", f"/v1/workspaces/team/tasks/{total.task_id}")(
        lambda _: json_reply(task_record(total.task_id, "succeeded"))
    )
    fake_api.route("GET", f"/v1/workspaces/team/tasks/{total.task_id}/result")(
        lambda _: json_reply({"value": 9})
    )
    assert total.get() == 9
    (chained,) = fake_api.calls("POST", f"{FUNCTIONS}/summarize_sales/tasks")
    assert chained.json()["inputs"] == [
        {
            "value": {"args": [{"$task": sales.task_id}], "kwargs": {"scale": 1}},
            "depends_on": [sales.task_id],
        }
    ]

    failure = {"kind": "user_error", "type": "ValueError", "message": "no sales"}
    _serve_task(fake_api, "summarize_sales", record_id(203), failure=failure)
    with pytest.raises(RemoteTaskError, match="no sales"):
        clients.summarize_sales.remote([])

    @fake_api.route("GET", f"{FUNCTIONS}/summarize_sales")
    def redeployed(_: ApiRequest) -> Reply:
        return json_reply(_function("summarize_sales", record_id(300), _contract(summarize_sales)))

    renewed = json.loads(_export("reports", "-o", str(output)).stdout)["version"]
    assert renewed != version
    assert f"v_{renewed}" in (output / "reports" / "__init__.py").read_text()
    lock = json.loads((output / "lazycloud-clients.lock.json").read_text())
    assert lock["reports"]["version"] == renewed


@pytest.mark.parametrize("pressed", ["admission", "wait"])
def test_ctrl_c_cancels_the_task_a_generated_function_started(
    tmp_path: Path, fake_api: FakeApi, pressed: str
) -> None:
    _serve_app(fake_api, contracts={"summarize_sales": _contract(summarize_sales)})
    assert _export("reports", "-o", str(tmp_path / "lazycloud_clients")).exit_code == 0
    sys.path.insert(0, str(tmp_path))
    clients = importlib.import_module("lazycloud_clients.reports")
    task_id = record_id(204)
    tasks = "/v1/workspaces/team/tasks"

    @fake_api.route("POST", f"{FUNCTIONS}/summarize_sales/run")
    def run(_: ApiRequest) -> Reply:
        if pressed == "admission":
            press_ctrl_c()
        return 200, {"Content-Type": "application/x-ndjson"}, ndjson({"task": task_record(task_id)})

    @fake_api.route("GET", f"{tasks}/{task_id}/logs")
    def follow(_: ApiRequest) -> Reply:
        press_ctrl_c()
        return 200, {}, b""

    fake_api.route("GET", f"{tasks}/{task_id}")(
        lambda _: json_reply(task_record(task_id, "running"))
    )

    fake_api.route("POST", f"{tasks}/{task_id}/cancel")(
        lambda _: json_reply(task_record(task_id, "cancelled"))
    )

    with pytest.raises(KeyboardInterrupt):
        clients.summarize_sales.remote([1])

    assert len(fake_api.calls("POST", f"{tasks}/{task_id}/cancel")) == 1


class Score(BaseModel):
    label: str
    confidence: float


def score_text(text: str, *, threshold: float = 0.5) -> Score:
    return Score(label=text, confidence=threshold)


SHOP_SCHEMA: dict[str, Any] = {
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
                        "schema": {"type": "integer"},
                    },
                    {"name": "q", "in": "query", "schema": {"type": "string"}},
                ],
                "responses": {
                    "200": {
                        "content": {
                            "application/json": {"schema": {"$ref": "#/components/schemas/Item"}}
                        }
                    }
                },
            }
        },
        "/items": {
            "post": {
                "operationId": "create_item",
                "requestBody": {
                    "required": True,
                    "content": {
                        "application/json": {"schema": {"$ref": "#/components/schemas/Item"}}
                    },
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
                "title": "Item",
                "type": "object",
                "required": ["name", "price"],
                "properties": {"name": {"type": "string"}, "price": {"type": "number"}},
            }
        }
    },
}


def _http_detail(
    api: FakeApi,
    index: int,
    kind: str,
    name: str,
    *,
    authorized: bool = True,
    contract: dict[str, Any] | None = None,
) -> dict[str, Any]:
    url = f"{api.url}/edge/{name}"
    spec: dict[str, object] = {
        "kind": kind,
        "name": name,
        "handler": f"reports:{name}",
        "source": {"sha256": "0" * 64},
        "image": {"python_version": "3.11"},
        "resources": {"cpu_millis": 500, "memory_mib": 1024},
        "timeout_seconds": 20,
        "authorized": authorized,
        "http": {"kind": kind, "methods": ["POST"]},
    }
    if contract is not None:
        spec["client_contract"] = contract
    return {
        "workload": _workload(index, name, kind=kind),
        "release": {
            "id": record_id(100 + index),
            "name": name,
            "version": 1,
            "created_at": NOW,
            "spec": spec,
        },
        "http": {
            "url": url,
            "version_url": url + "-v1",
            "release_url": url + "-r",
            "invoke_path": f"/i/{name}",
        },
    }


def _serve_http_app(api: FakeApi) -> None:
    endpoint = build_client_contract(score_text, kind=DeploymentKind.Endpoint)
    assert endpoint is not None
    details = {
        "score_text": _http_detail(
            api, 1, "endpoint", "score_text", contract=endpoint.model_dump(mode="json")
        ),
        "shop": _http_detail(api, 2, "web", "shop"),
        "status_page": _http_detail(api, 3, "web", "status_page", authorized=False),
    }
    api.route("GET", WORKLOADS)(
        lambda _: json_reply({"workloads": [d["workload"] for d in details.values()]})
    )
    api.route("GET", f"{APP}/(endpoint|web)/[^/]+")(
        lambda request: json_reply(details[request.path.rsplit("/", 1)[1]])
    )
    api.route("GET", "/edge/shop/openapi.json")(lambda _: json_reply(SHOP_SCHEMA))


def test_export_gives_endpoints_request_and_asgi_routes_typed_methods(
    tmp_path: Path, fake_api: FakeApi
) -> None:
    _serve_http_app(fake_api)
    output = tmp_path / "lazycloud_clients"

    result = _export("reports", "-o", str(output))

    assert result.exit_code == 0, result.output
    payload = json.loads(result.stdout)
    assert [(r["kind"], r["name"]) for r in payload["resources"]] == [
        ("endpoint", "score_text"),
        ("web", "shop"),
        ("web", "status_page"),
    ]
    assert payload["web_without_schema"] == ["status_page"]
    sys.path.insert(0, str(tmp_path))
    clients = importlib.import_module("lazycloud_clients.reports")
    assert str(inspect.signature(clients.score_text.request)) == (
        "(text: 'str', *, threshold: 'float' = 0.5) -> '_ScoreTextScore'"
    )

    fake_api.route("POST", "/edge/score_text")(
        lambda _: json_reply({"label": "spam", "confidence": 0.9})
    )
    assert clients.score_text.request("buy now", threshold=0.7) == clients.score_text.Score(
        label="spam", confidence=0.9
    )
    sent = fake_api.calls("POST", "/edge/score_text")[0]
    assert sent.json() == {"args": ["buy now"], "kwargs": {"threshold": 0.7}}
    assert sent.headers["authorization"] == f"Bearer {TOKEN}"

    fake_api.route("GET", "/edge/shop/items/7")(
        lambda _: json_reply({"name": "lamp", "price": 12.5})
    )
    item = clients.shop.get_item(item_id=7, q="desk")
    assert (item.name, item.price) == ("lamp", 12.5)
    assert fake_api.calls("GET", "/edge/shop/items/7")[0].query == {"q": ["desk"]}
    fake_api.route("POST", "/edge/shop/items")(lambda _: json_reply(41, 201))
    assert clients.shop.create_item(body=clients.shop.create_item_Item(name="mug", price=3)) == 41
    assert fake_api.calls("POST", "/edge/shop/items")[0].json() == {"name": "mug", "price": 3}

    fake_api.route("GET", "/edge/shop/items/8")(lambda _: json_reply({"detail": "no item 8"}, 404))
    with pytest.raises(HttpApiError, match="no item 8"):
        clients.shop.get_item(item_id=8)

    fake_api.route("GET", "/edge/status_page/health")(lambda _: (200, {}, b"ok"))
    response = clients.status_page.request(method="GET", path="/health")
    assert (response.status_code, response.text) == (200, "ok")
    assert "authorization" not in fake_api.calls("GET", "/edge/status_page/health")[0].headers

    schema = tmp_path / "status.json"
    schema.write_text(json.dumps({**SHOP_SCHEMA, "paths": {}}))
    exported = write_client_package(
        app="reports",
        workspace=None,
        output=output,
        openapi=OpenApiSources(files={"status_page": schema}),
    )
    assert exported["web_without_schema"] == []
    with pytest.raises(ClientGenerationError):
        write_client_package(
            app="reports",
            workspace=None,
            output=output,
            openapi=OpenApiSources(paths={"status_page": "/docs/openapi.json"}),
        )


@pytest.mark.parametrize(
    ("answer", "message", "code"),
    [
        ({"detail": "no item 8"}, "no item 8", ""),
        (
            {"code": "unavailable", "message": "every container is busy"},
            "every container is busy",
            "unavailable",
        ),
    ],
    ids=["the app's own error", "the platform's error"],
)
def test_a_generated_client_raises_the_message_of_an_app_or_platform_error(
    tmp_path: Path, fake_api: FakeApi, answer: dict[str, str], message: str, code: str
) -> None:
    _serve_http_app(fake_api)
    result = _export("reports", "-o", str(tmp_path / "lazycloud_clients"))
    assert result.exit_code == 0, result.output
    sys.path.insert(0, str(tmp_path))
    clients = importlib.import_module("lazycloud_clients.reports")

    fake_api.route("GET", "/edge/shop/items/8")(lambda _: json_reply(answer, 503))
    with pytest.raises(HttpApiError) as raised:
        clients.shop.get_item(item_id=8)
    assert (str(raised.value), raised.value.detail, raised.value.code) == (message, message, code)
    assert raised.value.status_code == 503
