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
    StreamAborted,
    json_reply,
    serve_deployment,
)
from tests.cli import invoke_cli, invoke_json
from tests.databases_api import (
    AUTO_GROW,
    BACKUPS,
    CREDENTIALS,
    DATABASES,
    DEFAULT_GIB,
    ONE,
    OPTIONS,
    SIZES,
    database_options,
    serve_databases,
)
from tests.project import deploy_project
from tests.records import record_id


@pytest.fixture
def databases_api(fake_api: FakeApi) -> FakeApi:
    serve_databases(fake_api)
    return fake_api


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
            database_options(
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
@pytest.mark.usefixtures("no_sleep")
def test_wait_returns_the_ready_database_or_raises_with_the_status_the_server_gave(
    databases_api: FakeApi,
) -> None:
    orders = Postgres("orders")
    created = orders.create()
    assert created.status.phase.value == "creating"
    drops = [StreamAborted] * 8

    @databases_api.route("GET", f"{DATABASES}/{created.id}")
    def read(_: ApiRequest) -> Reply:
        if drops:
            raise drops.pop()
        return json_reply({**created.model_dump(mode="json"), "status": {"phase": "ready"}})

    assert orders.wait().status.phase.value == "ready"
    assert drops == []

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
    assert invoke_json("database", "options")["volume"] == database_options()["volume"]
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
        "3 GiB used",
        "200Gi",
        "orders.db.example.test:5432",
        "orders-ro.db.example.test:5432",
        "us-east-1b",
        "streaming",
        "2 KiB behind",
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
