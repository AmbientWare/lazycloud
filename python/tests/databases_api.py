from __future__ import annotations

from typing import Any

from tests.api_server import TEAM, ApiRequest, FakeApi, Reply, error_reply, json_reply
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


def database_options(**extra: object) -> dict[str, object]:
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
        "data_bytes": 10493624320,
    }


def serve_databases(api: FakeApi) -> None:
    databases: dict[str, dict[str, Any]] = {}
    credentials: dict[str, dict[str, str]] = {}
    backups: dict[str, dict[str, Any]] = {}

    def found(request: ApiRequest) -> dict[str, Any] | None:
        return databases.get(request.path.split("/")[5])

    def missing() -> Reply:
        return error_reply("not_found", "database not found", 404)

    api.route("GET", OPTIONS)(lambda request: json_reply(database_options()))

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
