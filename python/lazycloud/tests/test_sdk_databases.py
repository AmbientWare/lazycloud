from __future__ import annotations

import time
from collections.abc import Callable
from pathlib import Path

import pytest
from lazycloud.cli.components.errors import ClientError
from lazycloud.contracts.api import DatabasePhase, DatabaseStatus
from lazycloud.exceptions import (
    ConfigurationError,
    DatabaseNotListedError,
    DatabaseNotReadyError,
)

from lazycloud import Postgres, Valkey
from tests.api_server import TEAM, FakeApi, json_reply, serve_deployment
from tests.cli import invoke_cli
from tests.databases_api import (
    CREDENTIALS,
    DATABASES,
    credential_record,
    database_record,
    serve_databases,
)
from tests.project import deploy_project
from tests.records import NOW

SHOP = """\
import lazycloud

app = lazycloud.App("shop")
orders = lazycloud.Postgres("orders", size="medium", disk="50Gi")
sessions = lazycloud.Valkey("web-sessions", cache=True, high_availability=True)
reports = orders.credential("reports", access="read_only")


@app.function(databases=[orders, reports, sessions])
def count_orders() -> str:
    return orders.url


worker = app.pod("worker", databases=[reports, sessions.credential("worker")])
"""


@pytest.mark.usefixtures("isolated_imports")
def test_a_deploy_creates_only_the_databases_and_credentials_that_are_missing_before_it_plans(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi
) -> None:
    serve_databases(fake_api)
    serve_deployment(fake_api, set())
    Postgres("orders", size="small").create()
    fake_api.requests.clear()

    deploy_project(tmp_path, monkeypatch, SHOP)

    created = [
        request.json()["name"]
        for request in fake_api.requests
        if request.method == "POST" and request.path.startswith(DATABASES)
    ]
    assert sorted(created) == ["reports", "web-sessions", "worker"]
    writes = [request.path for request in fake_api.requests if request.method == "POST"]
    plan = writes.index(f"{TEAM}/apps/shop/deployment-plan")
    assert not [path for path in writes[plan:] if path.startswith(DATABASES)]


@pytest.mark.usefixtures("isolated_imports")
@pytest.mark.parametrize(
    ("existing", "named"),
    [
        (lambda: Valkey("web-sessions", cache=True).create(), "LAZYCLOUD_DB_WEB_SESSIONS_RO_URL"),
        (lambda: Postgres("orders").create_credential("reports", "read_write"), "reports"),
    ],
    ids=["no high availability", "other access"],
)
def test_a_deploy_whose_declaration_an_existing_database_does_not_match_stops_before_it_plans(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    fake_api: FakeApi,
    existing: Callable[[], object],
    named: str,
) -> None:
    serve_databases(fake_api)
    serve_deployment(fake_api, set())
    Postgres("orders").create()
    existing()

    with pytest.raises(ConfigurationError, match=named):
        deploy_project(tmp_path, monkeypatch, SHOP)

    assert fake_api.calls("POST", f"{TEAM}/apps/shop/deployment-plan") == []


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

    assert (ledger.url, ledger.password, ledger.read_url, reports.url) == tuple(held.values())
    with pytest.raises(DatabaseNotListedError, match="ledger's credential reports"):
        _ = reports.read_url


@pytest.mark.usefixtures("no_sleep")
def test_waiting_for_a_database_that_failed_raises_the_servers_reason(fake_api: FakeApi) -> None:
    creating = database_record("orders", status=DatabaseStatus(phase=DatabasePhase.creating))
    failed = DatabaseStatus(phase=DatabasePhase.failed, message="the engine exited 78")
    fake_api.route("GET", DATABASES)(lambda _: json_reply({"databases": [creating]}))
    fake_api.route("GET", f"{DATABASES}/{creating['id']}")(
        lambda _: json_reply(database_record("orders", status=failed))
    )

    with pytest.raises(DatabaseNotReadyError, match="the engine exited 78"):
        Postgres("orders").wait()


def test_waiting_for_a_database_ends_when_its_time_does(
    fake_api: FakeApi, monkeypatch: pytest.MonkeyPatch
) -> None:
    creating = database_record("orders", status=DatabaseStatus(phase=DatabasePhase.creating))
    fake_api.route("GET", DATABASES)(lambda _: json_reply({"databases": [creating]}))
    fake_api.route("GET", f"{DATABASES}/{creating['id']}")(lambda _: json_reply(creating))
    slept: list[float] = []
    monkeypatch.setattr(time, "monotonic", lambda: sum(slept))
    monkeypatch.setattr(time, "sleep", slept.append)

    with pytest.raises(TimeoutError):
        Postgres("orders").wait(timeout=1)

    assert sum(slept) == 1


@pytest.mark.parametrize("url_secret", [None, "LAZYCLOUD_DB_ORDERS_PUBLIC_URL"])
def test_database_url_prints_only_the_url_of_a_public_database(
    fake_api: FakeApi, url_secret: str | None
) -> None:
    credential = credential_record("default", url_secret=url_secret)
    fake_api.route("GET", DATABASES)(
        lambda _: json_reply({"databases": [database_record("orders")]})
    )
    fake_api.route("GET", f"{CREDENTIALS}/default")(lambda _: json_reply(credential))
    fake_api.route("GET", f"{TEAM}/secrets/{url_secret}/value")(
        lambda _: json_reply(
            {"name": url_secret, "value": "postgres://x", "created_at": NOW, "updated_at": NOW}
        )
    )

    result = invoke_cli("database", "url", "orders")

    if url_secret is None:
        assert isinstance(result.exception, ClientError)
        assert result.exception.details.type == "not_public"
    else:
        assert result.stdout == "postgres://x\n"


def test_showing_a_database_says_what_it_waits_for_and_why_its_upgrade_failed(
    fake_api: FakeApi,
) -> None:
    shown = database_record(
        "orders",
        status=DatabaseStatus(phase=DatabasePhase.failed, message="its disk is gone"),
        upgrade_failure="its data was not converted",
    )
    fake_api.route("GET", DATABASES)(lambda _: json_reply({"databases": [shown]}))
    fake_api.route("GET", f"{DATABASES}/{shown['id']}")(lambda _: json_reply(shown))
    fake_api.route("GET", CREDENTIALS)(lambda _: json_reply({"credentials": []}))

    printed = invoke_cli("database", "show", "orders").stdout

    assert "its disk is gone" in printed
    assert "its data was not converted" in printed
