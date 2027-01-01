"""The part of the databases API a deploy uses.

Its records are built from the contract's types, so a field the contract adds
is missing here and not in an answer the SDK rejects.
"""

from __future__ import annotations

import uuid
from datetime import datetime

from lazycloud.contracts import api as contract
from pydantic import BaseModel

from tests.api_server import TEAM, ApiRequest, FakeApi, Reply, json_reply
from tests.records import NOW, record_id

DATABASES = f"{TEAM}/databases"
CREDENTIALS = f"{DATABASES}/[0-9a-f-]{{36}}/credentials"
OPTIONS = contract.DatabaseOptions(
    available=True,
    sizes=[],
    default_size="small",
    engines=[],
    disk=contract.DatabaseDiskOptions(
        min_gib=10,
        max_gib=1000,
        default_gib=20,
        auto_grow=contract.DatabaseDiskAutoGrow(
            at_percent=80, step_percent=20, step_min_gib=10, wait_hours=6
        ),
    ),
)


def wire(record: BaseModel) -> dict[str, object]:
    return record.model_dump(mode="json", exclude_none=True)


def database_record(
    name: str,
    *,
    engine: contract.DatabaseEngine = contract.DatabaseEngine.postgres,
    high_availability: bool = False,
    status: contract.DatabaseStatus | None = None,
    upgrade_failure: str | None = None,
) -> dict[str, object]:
    return wire(
        contract.Database(
            id=str(uuid.uuid5(uuid.NAMESPACE_DNS, name)),
            name=name,
            engine=engine,
            major_version=17,
            mode=contract.DatabaseMode.durable,
            size="small",
            cpu_millis=1000,
            memory_bytes=8 * 1024**3,
            status=status or contract.DatabaseStatus(phase=contract.DatabasePhase.ready),
            upgrade_failure=upgrade_failure,
            high_availability=high_availability,
            workload_id=record_id(900),
            created_at=datetime.fromisoformat(NOW),
        )
    )


def credential_record(
    name: str,
    access: contract.DatabaseCredentialAccess = contract.DatabaseCredentialAccess.admin,
    *,
    url_secret: str | None = None,
) -> dict[str, object]:
    return wire(
        contract.DatabaseCredential(
            name=name,
            access=access,
            default=name == "default",
            secrets=[],
            username=name,
            state=contract.DatabaseCredentialState.ready,
            url_secret=url_secret,
            created_at=datetime.fromisoformat(NOW),
            rotated_at=datetime.fromisoformat(NOW),
        )
    )


def serve_databases(api: FakeApi) -> None:
    databases: dict[str, dict[str, object]] = {}
    credentials: dict[str, list[dict[str, object]]] = {}

    api.route("GET", f"{DATABASES}/options")(lambda _: json_reply(wire(OPTIONS)))

    @api.route("GET", DATABASES)
    def find(request: ApiRequest) -> Reply:
        found = databases.get(request.query["name"][0])
        return json_reply({"databases": [found] if found else []})

    @api.route("POST", DATABASES)
    def create(request: ApiRequest) -> Reply:
        body = contract.CreateDatabaseRequest.model_validate(request.json())
        record = database_record(
            body.name,
            engine=body.engine or contract.DatabaseEngine.postgres,
            high_availability=body.high_availability,
        )
        databases[body.name] = record
        return json_reply(record, 201)

    @api.route("GET", CREDENTIALS)
    def list_credentials(request: ApiRequest) -> Reply:
        return json_reply({"credentials": credentials.get(request.path, [])})

    @api.route("POST", CREDENTIALS)
    def create_credential(request: ApiRequest) -> Reply:
        body = contract.CreateDatabaseCredentialRequest.model_validate(request.json())
        record = credential_record(body.name, body.access)
        credentials.setdefault(request.path, []).append(record)
        return json_reply(record, 201)
