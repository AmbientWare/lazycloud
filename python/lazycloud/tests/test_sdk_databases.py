from __future__ import annotations

from collections.abc import Callable
from pathlib import Path
from typing import Any, cast

import pytest
from lazycloud.abstractions.database import (
    DatabaseNotFoundError,
    DatabaseNotListedError,
    DatabaseNotReadyError,
    DatabaseOperationError,
    DatabaseUnavailableError,
)
from lazycloud.cli.components.errors import ClientError
from lazycloud.clients.api import ApiError

from lazycloud import Postgres, Valkey
from tests.api_server import (
    TEAM,
    ApiRequest,
    FakeApi,
    Reply,
    error_reply,
    json_reply,
    serve_deployment,
)
from tests.cli import invoke_cli, invoke_json
from tests.project import deploy_project
from tests.records import NOW, ndjson, record_id

DATABASES = f"{TEAM}/databases"
OPTIONS = f"{DATABASES}/options"
BACKUPS = f"{TEAM}/database-backups"
ONE = f"{DATABASES}/[0-9a-f-]{{36}}"
CREDENTIALS = ONE + "/credentials"
SIZES = {
    "small": (1000, 8 * 1024**3),
    "medium": (2000, 16 * 1024**3),
    "large": (4000, 32 * 1024**3),
}
ENGINES = {"postgres": (17, 5432), "valkey": (8, 6379)}
DEFAULT_GIB = 20
AUTO_GROW = {"at_percent": 75, "step_percent": 15, "step_min_gib": 12, "wait_hours": 7}


def _options(**extra: object) -> dict[str, object]:
    return {
        "available": True,
        "sizes": [
            {
                "name": name,
                "cpu_millis": cpu,
                "memory_bytes": memory,
                "monthly_nanos": cpu * 10**7,
                "high_availability_monthly_nanos": cpu * 15 * 10**6,
            }
            for name, (cpu, memory) in SIZES.items()
        ],
        "engines": [
            {"engine": engine, "major_version": major, "port": port}
            for engine, (major, port) in ENGINES.items()
        ],
        "volume": {
            "min_gib": 10,
            "max_gib": 16384,
            "default_gib": DEFAULT_GIB,
            "auto_grow": AUTO_GROW,
        },
        **extra,
    }


def _database(index: int, body: dict[str, Any]) -> dict[str, Any]:
    name: str = body["name"]
    engine: str = body["engine"]
    cpu_millis, memory_bytes = SIZES[body["size"]]
    major, _ = ENGINES[engine]
    record: dict[str, Any] = {
        "id": record_id(index),
        "name": name,
        "engine": engine,
        "major_version": major,
        "mode": body.get("mode", "durable"),
        "size": body["size"],
        "cpu_millis": cpu_millis,
        "memory_bytes": memory_bytes,
        "status": {"phase": "creating", "reason": "waiting_for_host"},
        "workload_id": record_id(900 + index),
        "created_at": NOW,
    }
    if record["mode"] == "durable":
        gib = body.get("volume_gib", DEFAULT_GIB)
        record["volume"] = {"size_gib": gib, "target_gib": gib, "used_bytes": 3 * 1024**3}
    if "restore_from" in body:
        record["restored_from"] = body["restore_from"]
    _replicate(record, body.get("high_availability", False))
    _publish(record, body.get("public", False))
    return record


def _replicate(record: dict[str, Any], high_availability: bool) -> None:
    name: str = record["name"]
    record["high_availability"] = high_availability
    nodes: list[dict[str, Any]] = [{"role": "primary", "phase": "ready", "zone": "us-east-1a"}]
    record["nodes"] = nodes
    record.setdefault("public", False)
    for key in ("sync_state", "public_read_host"):
        record.pop(key, None)
    if high_availability:
        if record["public"]:
            record["public_read_host"] = f"{name}-ro.db.example.test"
        nodes.append(
            {
                "role": "standby",
                "phase": "ready",
                "zone": "us-east-1b",
                "streaming": True,
                "lag_bytes": 2048,
            }
        )
        if record["engine"] == "postgres":
            record["sync_state"] = "sync"


def _publish(record: dict[str, Any], public: bool) -> None:
    record["public"] = public
    for key in ("public_host", "public_port", "public_read_host"):
        record.pop(key, None)
    if public:
        record["public_host"] = f"{record['name']}.db.example.test"
        record["public_port"] = 5432
        if record["high_availability"]:
            record["public_read_host"] = f"{record['name']}-ro.db.example.test"


def _credential(database: dict[str, Any], name: str, access: str) -> dict[str, Any]:
    default = name == "default"
    username = {"postgres": "postgres", "valkey": "default"}[database["engine"]]
    stem = "LAZYCLOUD_DB_" + database["name"].replace("-", "_").upper()
    stem += "" if default else f"__{name.upper()}"
    record: dict[str, Any] = {
        "name": name,
        "access": access,
        "default": default,
        "username": username if default else name,
        "state": "ready",
        "created_at": NOW,
        "rotated_at": NOW,
        "secrets": [{"name": f"{stem}_URL", "holds": "url"}],
    }
    if database["public"]:
        record["url_secret"] = f"{stem}_PUBLIC_URL"
        record["secrets"].append({"name": f"{stem}_PUBLIC_URL", "holds": "public_url"})
        if database["high_availability"]:
            record["read_url_secret"] = f"{stem}_RO_PUBLIC_URL"
    return record


def _backup(index: int, database: dict[str, Any], kind: str) -> dict[str, Any]:
    return {
        "id": record_id(index),
        "database_id": database["id"],
        "database_name": database["name"],
        "engine": database["engine"],
        "major_version": database["major_version"],
        "kind": kind,
        "state": "ready",
        "taken_at": NOW,
        "bytes": 15 * 1024**3,
        "billed_bytes": 10493624320,
    }


@pytest.fixture
def databases_api(fake_api: FakeApi) -> FakeApi:
    databases: dict[str, dict[str, Any]] = {}
    credentials: dict[str, dict[str, str]] = {}
    backups: dict[str, dict[str, Any]] = {}

    def found(request: ApiRequest) -> dict[str, Any] | None:
        return databases.get(request.path.split("/")[5])

    def missing() -> Reply:
        return error_reply("not_found", "database not found", 404)

    api = fake_api
    api.route("GET", OPTIONS)(lambda request: json_reply(_options()))

    @api.route("GET", DATABASES)
    def listing(request: ApiRequest) -> Reply:
        ordered = sorted(
            (
                {key: value for key, value in item.items() if key != "nodes"}
                for item in databases.values()
            ),
            key=lambda item: item["name"],
        )
        if "name" in request.query:
            return json_reply(
                {
                    "databases": [
                        item for item in ordered if item["name"] == request.query["name"][0]
                    ]
                }
            )
        cursor = request.query.get("cursor", [""])[0]
        page = [item for item in ordered if item["name"] > cursor][:2]
        payload: dict[str, object] = {"databases": page}
        if page and page[-1] is not ordered[-1]:
            payload["next_cursor"] = page[-1]["name"]
        return json_reply(payload)

    @api.route("POST", DATABASES)
    def create(request: ApiRequest) -> Reply:
        body: dict[str, Any] = request.json()
        if any(item["name"] == body["name"] for item in databases.values()):
            return error_reply("conflict", f"a database named {body['name']} exists", 409)
        if "restore_from" in body:
            body = {**body, "engine": backups[body["restore_from"]]["engine"]}
        record = _database(len(databases) + 10, body)
        databases[record["id"]] = record
        credentials[record["id"]] = {"default": "admin"}
        return json_reply(record, 201)

    @api.route("GET", ONE)
    def get(request: ApiRequest) -> Reply:
        record = found(request)
        if record is None:
            return missing()
        if record["status"]["phase"] in ("creating", "starting"):
            record["status"] = {"phase": "ready"}
        return json_reply(record)

    @api.route("PATCH", ONE)
    def update(request: ApiRequest) -> Reply:
        record = found(request)
        if record is None:
            return missing()
        body: dict[str, Any] = request.json()
        if "size" in body:
            record["size"] = body["size"]
            record["cpu_millis"], record["memory_bytes"] = SIZES[body["size"]]
        if "volume_gib" in body:
            record["volume"]["target_gib"] = body["volume_gib"]
        if body.get("volume_auto_grow"):
            record["volume"]["auto_grow_limit_gib"] = body["volume_auto_grow_limit_gib"]
        elif "volume_auto_grow" in body:
            del record["volume"]["auto_grow_limit_gib"]
        if "high_availability" in body:
            _replicate(record, body["high_availability"])
        if "public" in body:
            _publish(record, body["public"])
        return json_reply(record)

    @api.route("DELETE", ONE)
    def delete(request: ApiRequest) -> Reply:
        record = databases.pop(request.path.split("/")[5], None)
        if record is None:
            return missing()
        if request.query.get("final_backup") == ["false"] or "volume" not in record:
            return json_reply({})
        final = _backup(500 + len(backups), record, "final")
        backups[final["id"]] = final
        return json_reply({"final_backup_id": final["id"]})

    @api.route("POST", ONE + "/(start|stop)")
    def run(request: ApiRequest) -> Reply:
        record = found(request)
        if record is None:
            return missing()
        stopping = request.path.endswith("/stop")
        record["status"] = {"phase": "stopping" if stopping else "starting"}
        return json_reply(record)

    @api.route("GET", CREDENTIALS)
    def list_credentials(request: ApiRequest) -> Reply:
        record = found(request)
        if record is None:
            return missing()
        owned = credentials[record["id"]].items()
        return json_reply({"credentials": [_credential(record, *item) for item in owned]})

    @api.route("POST", CREDENTIALS)
    def create_credential(request: ApiRequest) -> Reply:
        record = found(request)
        if record is None:
            return missing()
        body: dict[str, Any] = request.json()
        owned = credentials[record["id"]]
        if body["name"] in owned:
            return error_reply("conflict", f"credential {body['name']} exists", 409)
        owned[body["name"]] = body.get("access", "read_write")
        return json_reply(_credential(record, body["name"], owned[body["name"]]), 201)

    def credential(request: ApiRequest) -> tuple[dict[str, Any], str, str] | None:
        record = found(request)
        name = request.path.split("/")[7]
        if record is None or name not in credentials[record["id"]]:
            return None
        return record, name, credentials[record["id"]][name]

    @api.route("GET", CREDENTIALS + "/[a-z0-9_]+")
    def get_credential(request: ApiRequest) -> Reply:
        named = credential(request)
        return json_reply(_credential(*named)) if named else missing()

    @api.route("POST", CREDENTIALS + "/[a-z0-9_]+/rotate")
    def rotate_credential(request: ApiRequest) -> Reply:
        named = credential(request)
        if named is None:
            return missing()
        restarted = [{"app": "shop", "kind": "function", "name": "count_orders"}]
        return json_reply({"credential": _credential(*named), "restarted_workloads": restarted})

    @api.route("DELETE", CREDENTIALS + "/[a-z0-9_]+")
    def delete_credential(request: ApiRequest) -> Reply:
        named = credential(request)
        if named is None:
            return missing()
        if named[1] == "default":
            return error_reply("conflict", "the default credential cannot be deleted", 409)
        del credentials[named[0]["id"]][named[1]]
        return 204, {}, b""

    @api.route("GET", f"{TEAM}/secrets/[A-Z0-9_]+/value")
    def secret_value(request: ApiRequest) -> Reply:
        name = request.path.split("/")[5]
        return json_reply(
            {"name": name, "value": f"url-in-{name}", "created_at": NOW, "updated_at": NOW}
        )

    @api.route("GET", ONE + "/logs")
    def logs(request: ApiRequest) -> Reply:
        entry: dict[str, object] = {
            "id": 1,
            "stream": "stderr",
            "data": "ready to accept connections",
            "time": NOW,
        }
        return 200, {"Content-Type": "application/x-ndjson"}, ndjson(entry)

    @api.route("POST", ONE + "/backups")
    def back_up(request: ApiRequest) -> Reply:
        record = found(request)
        if record is None:
            return missing()
        taken = _backup(500 + len(backups), record, "manual")
        backups[taken["id"]] = taken
        return json_reply({**taken, "state": "creating"}, 201)

    @api.route("GET", BACKUPS)
    def list_backups(request: ApiRequest) -> Reply:
        only = request.query.get("database_id", [None])[0]
        return json_reply(
            {"backups": [item for item in backups.values() if only in (None, item["database_id"])]}
        )

    @api.route("GET", BACKUPS + "/[0-9a-f-]{36}")
    def get_backup(request: ApiRequest) -> Reply:
        record = backups.get(request.path.rsplit("/", 1)[1])
        return json_reply(record) if record else error_reply("not_found", "no such backup", 404)

    @api.route("DELETE", BACKUPS + "/[0-9a-f-]{36}")
    def delete_backup(request: ApiRequest) -> Reply:
        if backups.pop(request.path.rsplit("/", 1)[1], None) is None:
            return error_reply("not_found", "no such backup", 404)
        return 204, {}, b""

    return api


SHOP = """\
import lazycloud

app = lazycloud.App("shop")
orders = lazycloud.Postgres("orders", size="medium", disk="50Gi")
sessions = lazycloud.Valkey("web-sessions", cache=True, high_availability=True)
reports = orders.credential("reports", access="read_only")


@app.function(databases=[orders, sessions], secrets=["STRIPE_KEY"])
def count_orders() -> str:
    return orders.url


worker = app.pod(name="worker", databases=[reports, sessions.credential("worker")])
"""


@pytest.mark.usefixtures("isolated_imports")
def test_a_deploy_creates_missing_databases_before_it_plans_and_adds_their_secrets_to_workloads(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, databases_api: FakeApi
) -> None:
    serve_deployment(databases_api, set())
    Postgres("orders", size="small").create()
    Postgres("orders").create_credential("reports", "read_only")

    deploy_project(tmp_path, monkeypatch, SHOP)

    created = [request.json() for request in databases_api.calls("POST", DATABASES)]
    assert created[1:] == [
        {
            "name": "web-sessions",
            "size": "small",
            "engine": "valkey",
            "mode": "cache",
            "high_availability": True,
        }
    ]
    calls = [(request.method, request.path) for request in databases_api.requests]
    plan = calls.index(("POST", f"{TEAM}/apps/shop/deployment-plan"))
    assert max(n for n, call in enumerate(calls) if call == ("POST", DATABASES)) < plan
    assert Postgres("orders").get().size == "small"
    assert [request.json() for request in databases_api.calls("POST", CREDENTIALS)] == [
        {"name": "reports", "access": "read_only"},
        {"name": "worker", "access": "read_write"},
    ]
    assert (
        max(n for n, call in enumerate(calls) if call[0] == "POST" and "/credentials" in call[1])
        < plan
    )
    (deploy,) = databases_api.calls("POST", f"{TEAM}/apps/shop/deployments")
    assert {spec["name"]: spec["secrets"] for spec in deploy.json()["workloads"]} == {
        "count_orders": [
            "STRIPE_KEY",
            "LAZYCLOUD_DB_ORDERS_URL",
            "LAZYCLOUD_DB_ORDERS_PASSWORD",
            "LAZYCLOUD_DB_WEB_SESSIONS_URL",
            "LAZYCLOUD_DB_WEB_SESSIONS_PASSWORD",
            "LAZYCLOUD_DB_WEB_SESSIONS_RO_URL",
        ],
        "worker": [
            "LAZYCLOUD_DB_ORDERS__REPORTS_URL",
            "LAZYCLOUD_DB_WEB_SESSIONS__WORKER_URL",
            "LAZYCLOUD_DB_WEB_SESSIONS__WORKER_RO_URL",
        ],
    }


@pytest.mark.usefixtures("isolated_imports")
@pytest.mark.parametrize(
    ("existing", "named"),
    [
        (lambda: Valkey("web-sessions", cache=True).create(), "LAZYCLOUD_DB_WEB_SESSIONS_RO_URL"),
        (
            lambda: Postgres("orders").create_credential("reports", "read_write"),
            "reports",
        ),
    ],
)
def test_a_deploy_whose_declaration_an_existing_database_does_not_match_stops_before_it_plans(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    databases_api: FakeApi,
    existing: Callable[[], object],
    named: str,
) -> None:
    serve_deployment(databases_api, set())
    Postgres("orders").create()
    existing()

    with pytest.raises(DatabaseOperationError, match=named):
        deploy_project(tmp_path, monkeypatch, SHOP)

    assert databases_api.calls("POST", f"{TEAM}/apps/shop/deployment-plan") == []


def test_the_sdk_finds_a_database_by_name_and_sends_each_change_the_contract_defines(
    databases_api: FakeApi,
) -> None:
    Valkey("cache", cache=True).create()
    queue = Valkey("queue", size="medium").create()
    assert databases_api.calls("POST", DATABASES)[-1].json() == {
        "name": "queue",
        "size": "medium",
        "engine": "valkey",
        "mode": "durable",
    }
    assert queue.volume is not None and queue.volume.size_gib == DEFAULT_GIB
    orders = Postgres("orders", disk="50Gi")
    created = orders.create()

    assert databases_api.calls("POST", DATABASES)[-1].json() == {
        "name": "orders",
        "size": "small",
        "engine": "postgres",
        "mode": "durable",
        "volume_gib": 50,
    }
    assert orders.create().id == created.id
    assert len(databases_api.calls("POST", DATABASES)) == 3
    assert [item.name for item in Postgres.list()] == ["orders"]
    assert [item.name for item in Valkey.list()] == ["cache", "queue"]
    assert [size.name for size in Postgres.options().sizes] == list(SIZES)

    one = f"{DATABASES}/{created.id}"
    assert orders.resize("large").cpu_millis == 4000
    grown = orders.grow("80Gi").volume
    assert grown is not None and (grown.size_gib, grown.target_gib) == (50, 80)
    assert orders.update(high_availability=True).high_availability
    assert orders.update(public=True, high_availability=False).public_host is not None
    limited = orders.update(disk_limit="200Gi").volume
    assert limited is not None and limited.auto_grow_limit_gib == 200
    fixed = orders.update(auto_grow=False).volume
    assert fixed is not None and fixed.auto_grow_limit_gib is None
    assert [request.json() for request in databases_api.calls("PATCH", one)] == [
        {"size": "large"},
        {"volume_gib": 80},
        {"high_availability": True},
        {"high_availability": False, "public": True},
        {"volume_auto_grow": True, "volume_auto_grow_limit_gib": 200},
        {"volume_auto_grow": False},
    ]
    for refused in (
        orders.update,
        lambda: orders.update(disk_limit="big"),
        lambda: orders.update(disk_limit="200Gi", auto_grow=False),
        lambda: orders.update(auto_grow=True),
    ):
        with pytest.raises(ValueError):
            refused()
    assert orders.stop().status.phase.value == "stopping"
    assert orders.start().status.phase.value == "starting"
    assert [entry.data for entry in orders.logs(tail=5)] == ["ready to accept connections"]
    assert databases_api.calls("GET", ONE + "/logs")[-1].query == {"after": ["0"], "tail": ["5"]}

    taken = orders.backup()
    assert [backup.id for backup in orders.backups()] == [taken.id]
    copy = Postgres("orders-copy", size="medium").restore(taken.id)
    assert copy.restored_from == taken.id
    assert databases_api.calls("POST", DATABASES)[-1].json() == {
        "name": "orders-copy",
        "size": "medium",
        "restore_from": str(taken.id),
    }
    ledger = Postgres("ledger", high_availability=True, public=True)
    served = ledger.create()
    assert databases_api.calls("POST", DATABASES)[-1].json() == {
        "name": "ledger",
        "size": "small",
        "engine": "postgres",
        "mode": "durable",
        "high_availability": True,
        "public": True,
    }
    assert [node.role.value for node in served.nodes or []] == ["primary", "standby"]
    reports = ledger.create_credential("reports", "read_only")
    assert (reports.url_secret, reports.read_url_secret) == (
        "LAZYCLOUD_DB_LEDGER__REPORTS_PUBLIC_URL",
        "LAZYCLOUD_DB_LEDGER__REPORTS_RO_PUBLIC_URL",
    )
    assert [item.name for item in ledger.credentials()] == ["default", "reports"]
    assert [item.name for item in ledger.rotate_credential().restarted_workloads] == [
        "count_orders"
    ]
    assert ledger.rotate_credential("reports").credential.name == "reports"
    ledger.delete_credential("reports")
    with pytest.raises(DatabaseOperationError, match="conflict"):
        ledger.delete_credential("default")
    assert [
        request.path.rsplit("/", 2)[1:]
        for request in databases_api.calls("POST", CREDENTIALS + "/.+")
    ] == [
        ["default", "rotate"],
        ["reports", "rotate"],
    ]
    with pytest.raises(DatabaseOperationError):
        Valkey("orders-cache").restore(taken.id)

    assert orders.delete().final_backup_id is not None
    assert Postgres("orders-copy").delete(final_backup=False).final_backup_id is None
    assert [request.query for request in databases_api.calls("DELETE", ONE)] == [
        {},
        {"final_backup": ["false"]},
    ]
    Postgres.delete_backup(taken.id)
    assert databases_api.calls("DELETE", f"{BACKUPS}/{taken.id}")


def test_a_handle_reads_what_its_workload_was_given_and_says_what_to_list(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    ledger = Postgres("ledger", high_availability=True)
    reports = ledger.credential("reports", access="read_only")
    held = {
        "LAZYCLOUD_DB_LEDGER_URL": "postgres://ledger",
        "LAZYCLOUD_DB_LEDGER_PASSWORD": "hunter2",
        "LAZYCLOUD_DB_LEDGER_RO_URL": "postgres://ledger-ro",
        "LAZYCLOUD_DB_LEDGER__REPORTS_URL": "postgres://reports",
    }
    for name, value in held.items():
        monkeypatch.setenv(name, value)
    monkeypatch.delenv("LAZYCLOUD_DB_LEDGER__REPORTS_RO_URL", raising=False)

    assert (ledger.url, ledger.password, ledger.read_url, reports.url) == tuple(held.values())
    with pytest.raises(DatabaseNotListedError, match="ledger's credential reports"):
        _ = reports.read_url


def test_a_database_operation_fails_with_a_typed_error_that_keeps_its_cause(
    databases_api: FakeApi,
) -> None:
    Valkey("orders").create()

    with pytest.raises(DatabaseNotFoundError):
        Postgres("absent").stop()
    with pytest.raises(DatabaseOperationError):
        Postgres("orders").get()
    with pytest.raises(DatabaseOperationError, match="not_found") as refused:
        Valkey("orders", cache=True).restore(record_id(1))
    assert isinstance(refused.value.__cause__, ApiError)
    assert refused.value.__cause__.status_code == 404


def test_a_workspace_that_cannot_have_databases_gets_the_servers_reason_and_no_create(
    databases_api: FakeApi,
) -> None:
    message = "Connect an AWS account that lets LazyCloud keep database volumes."
    databases_api.route("GET", OPTIONS)(
        lambda request: json_reply(
            _options(
                available=False,
                unavailable_reason="account_lacks_volumes",
                unavailable_message=message,
            )
        )
    )

    with pytest.raises(DatabaseUnavailableError, match=message) as refused:
        Postgres("orders").create()
    assert refused.value.reason is not None
    assert refused.value.reason.value == "account_lacks_volumes"
    result = invoke_cli("database", "create", "orders", "--engine", "postgres")
    assert isinstance(result.exception, DatabaseUnavailableError)
    assert databases_api.calls("POST", DATABASES) == []


@pytest.mark.usefixtures("no_sleep")
def test_wait_returns_the_ready_database_or_raises_with_the_status_the_server_gave(
    databases_api: FakeApi,
) -> None:
    orders = Postgres("orders")
    created = orders.create()
    assert created.status.phase.value == "creating"

    assert orders.wait().status.phase.value == "ready"

    failed = {"phase": "failed", "reason": "start_failed", "message": "the engine exited 78"}
    databases_api.route("GET", f"{DATABASES}/{created.id}")(
        lambda request: json_reply({**created.model_dump(mode="json"), "status": failed})
    )
    orders.start()
    with pytest.raises(
        DatabaseNotReadyError, match="orders failed: the engine exited 78"
    ) as raised:
        orders.wait()
    assert raised.value.database.status.reason is not None
    assert raised.value.database.status.reason.value == "start_failed"
    orders.stop()
    with pytest.raises(DatabaseNotReadyError, match="orders is stopped"):
        orders.wait()


@pytest.mark.parametrize(
    "declare",
    [
        lambda: Postgres("Orders"),
        lambda: Postgres("orders", disk="512Mi"),
        lambda: Postgres("orders", disk="big"),
        lambda: Valkey("cache", cache=True, disk="20Gi"),
        lambda: Postgres("orders-ro"),
        lambda: Postgres("orders-public"),
        lambda: Postgres("orders").credential("Reports"),
        lambda: Postgres("orders").credential("1reports"),
        lambda: Postgres("orders").credential("reports_"),
        lambda: Postgres("orders").credential("r" * 32),
        lambda: Postgres("orders").credential("reports", access=cast(Any, "owner")),
    ],
)
def test_a_declaration_no_database_can_have_is_refused_where_it_is_written(declare: Any) -> None:
    with pytest.raises(ValueError):
        declare()


@pytest.mark.usefixtures("no_sleep")
def test_cli_database_commands_address_a_database_by_name_and_print_what_the_api_returned(
    databases_api: FakeApi,
) -> None:
    created = invoke_json(
        "database", "create", "orders", "--engine", "postgres", "--size", "medium", "--disk", "50Gi"
    )
    assert databases_api.calls("POST", DATABASES)[-1].json() == {
        "name": "orders",
        "size": "medium",
        "engine": "postgres",
        "volume_gib": 50,
    }
    waited = invoke_json(
        "database",
        "create",
        "cache",
        "--engine",
        "valkey",
        "--cache",
        "--high-availability",
        "--public",
        "--wait",
    )
    assert waited["status"]["phase"] == "ready"
    assert databases_api.calls("POST", DATABASES)[-1].json() == {
        "name": "cache",
        "size": "small",
        "engine": "valkey",
        "mode": "cache",
        "high_availability": True,
        "public": True,
    }
    assert invoke_cli("database", "create", "orders", "--engine", "postgres").exit_code != 0
    both = invoke_cli("database", "create", "c", "--engine", "valkey", "--cache", "--disk", "5Gi")
    assert both.exit_code == 2
    assert len(databases_api.calls("POST", DATABASES)) == 3

    assert [row["name"] for row in invoke_json("database", "list")] == ["cache", "orders"]
    got = invoke_json("database", "get", "orders")
    assert [item["name"] for item in got.pop("credentials")] == ["default"]
    assert got == {**created, "status": got["status"]}
    assert "2 CPU" in invoke_cli("database", "get", "orders").stdout
    private = invoke_cli("--json", "database", "url", "orders")
    assert isinstance(private.exception, ClientError)
    assert private.exception.details.type == "not_public"
    assert invoke_json("database", "options")["volume"] == _options()["volume"]
    rule = invoke_cli("database", "options").stdout
    assert all(str(number) in rule for number in AUTO_GROW.values())
    replicated = invoke_json("database", "update", "orders", "--high-availability", "--public")
    assert replicated["public_read_host"] == "orders-ro.db.example.test"
    assert databases_api.calls("PATCH", ONE)[-1].json() == {
        "high_availability": True,
        "public": True,
    }
    limited = invoke_json("database", "update", "orders", "--disk-limit", "200Gi")
    assert limited["volume"]["auto_grow_limit_gib"] == 200
    assert databases_api.calls("PATCH", ONE)[-1].json() == {
        "volume_auto_grow": True,
        "volume_auto_grow_limit_gib": 200,
    }
    shown = invoke_cli("database", "get", "orders").stdout
    for part in (
        "3.0 GiB used",
        "200Gi",
        "orders.db.example.test:5432",
        "orders-ro.db.example.test:5432",
        "us-east-1b",
        "streaming",
        "2.0 KiB behind",
    ):
        assert part in shown

    created_credential = invoke_json(
        "database", "credential", "create", "orders", "reports", "--access", "read_only"
    )
    assert databases_api.calls("POST", CREDENTIALS)[-1].json() == {
        "name": "reports",
        "access": "read_only",
    }
    assert created_credential["url_secret"] == "LAZYCLOUD_DB_ORDERS__REPORTS_PUBLIC_URL"
    assert [row["name"] for row in invoke_json("database", "credential", "list", "orders")] == [
        "default",
        "reports",
    ]
    postgres_url = invoke_cli("database", "url", "orders")
    assert (postgres_url.stdout, postgres_url.stderr) == (
        "url-in-LAZYCLOUD_DB_ORDERS_PUBLIC_URL\n",
        "",
    )
    valkey_url = invoke_cli("database", "url", "cache")
    assert valkey_url.stdout == "url-in-LAZYCLOUD_DB_CACHE_PUBLIC_URL\n"
    assert "--sni cache.db.example.test" in valkey_url.stderr
    assert (
        invoke_json("database", "url", "orders", "--credential", "reports", "--read")["url"]
        == "url-in-LAZYCLOUD_DB_ORDERS__REPORTS_RO_PUBLIC_URL"
    )
    rotated = invoke_cli("database", "credential", "rotate", "orders")
    assert "shop/function/count_orders" in rotated.stdout
    assert databases_api.calls("POST", CREDENTIALS + "/default/rotate")
    assert invoke_json("database", "credential", "delete", "orders", "reports", "--yes") == {
        "database": "orders",
        "name": "reports",
        "deleted": True,
    }
    refused = invoke_cli("database", "credential", "delete", "orders", "default", "--yes")
    assert refused.exit_code != 0
    assert invoke_json(
        "database", "update", "orders", "--no-high-availability", "--no-public", "--no-auto-grow"
    ) == {
        **created,
        "status": replicated["status"],
        "public": False,
    }
    assert databases_api.calls("PATCH", ONE)[-1].json() == {
        "high_availability": False,
        "public": False,
        "volume_auto_grow": False,
    }
    assert invoke_cli("database", "update", "orders").exit_code == 2
    assert invoke_cli("database", "update", "orders", "--disk-limit", "big").exit_code == 2
    assert len(databases_api.calls("PATCH", ONE)) == 3
    assert invoke_json("database", "resize", "orders", "large")["size"] == "large"
    assert invoke_json("database", "grow", "orders", "80Gi")["volume"]["target_gib"] == 80
    assert invoke_json("database", "stop", "orders")["status"]["phase"] == "stopping"
    assert invoke_json("database", "start", "orders")["status"]["phase"] == "starting"
    assert invoke_json("database", "start", "orders", "--wait")["status"]["phase"] == "ready"
    assert [row["data"] for row in invoke_json("database", "logs", "orders", "-n", "20")] == [
        "ready to accept connections"
    ]
    assert databases_api.calls("GET", ONE + "/logs")[-1].query["tail"] == ["20"]
    missing = invoke_cli("--json", "database", "stop", "absent")
    assert isinstance(missing.exception, ClientError)
    assert missing.exception.details.type == "not_found"

    backup = invoke_json("database", "backup", "create", "orders")
    assert [row["id"] for row in invoke_json("database", "backup", "list", "orders")] == [
        backup["id"]
    ]
    assert "9.8 GiB" in invoke_cli("database", "backup", "list", "orders").stdout
    assert invoke_json("database", "backup", "list", "cache") == []
    restored = invoke_json("database", "backup", "restore", backup["id"], "orders-copy")
    assert restored["restored_from"] == backup["id"]
    assert databases_api.calls("POST", DATABASES)[-1].json() == {
        "name": "orders-copy",
        "size": "small",
        "restore_from": backup["id"],
    }
    assert invoke_json("database", "backup", "delete", backup["id"], "--yes") == {
        "id": backup["id"],
        "deleted": True,
    }

    kept = invoke_json("database", "delete", "orders", "--yes")
    assert kept["deleted"] is True and kept["final_backup_id"]
    assert invoke_json("database", "delete", "orders-copy", "--yes", "--no-final-backup") == {
        "name": "orders-copy",
        "deleted": True,
        "final_backup_id": None,
        "kept_backup_id": None,
    }
    assert [request.query for request in databases_api.calls("DELETE", ONE)] == [
        {},
        {"final_backup": ["false"]},
    ]
