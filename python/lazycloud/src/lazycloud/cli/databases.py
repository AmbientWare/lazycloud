from __future__ import annotations

import sys
from functools import partial
from typing import Annotated

import typer
from pydantic import JsonValue
from rich.console import Group, RenderableType

from lazycloud._terminal.cards import notice_card, result_card
from lazycloud._terminal.formatting import cpus, timestamp
from lazycloud.abstractions.database import (
    DEFAULT_DATABASE_SIZE,
    create_database,
    credential_request,
    database_request,
    database_update_request,
    database_volume_gib,
    status_text,
    wait_ready,
)
from lazycloud.cli.components.errors import ClientError
from lazycloud.cli.components.ids import parse_id
from lazycloud.cli.components.output import (
    emit,
    json_output_enabled,
    print_json_line,
    table,
    write_stream,
)
from lazycloud.cli.components.prompts import confirm_destructive
from lazycloud.cli.control import workspace_databases
from lazycloud.cli.logs import print_logs
from lazycloud.clients.api import pages
from lazycloud.clients.databases import DatabasesClient
from lazycloud.contracts import api
from lazycloud.terminal import Terminal

database_app = typer.Typer(help="Manage databases.")
backup_app = typer.Typer(help="Manage database backups.")
database_app.add_typer(backup_app, name="backup")
credential_app = typer.Typer(help="Manage the users a database's clients sign in as.")
database_app.add_typer(credential_app, name="credential")

WorkspaceOption = Annotated[str | None, typer.Option("--workspace")]
SizeOption = Annotated[
    str, typer.Option("--size", help="A size from `lazycloud database options`.")
]
WaitOption = Annotated[
    bool, typer.Option("--wait", help="Wait until the database is ready or has failed.")
]
HighAvailabilityOption = Annotated[
    bool,
    typer.Option(
        "--high-availability/--no-high-availability",
        help="A standby in another availability zone that takes over when the primary fails "
        "and serves reads.",
    ),
]
PublicOption = Annotated[
    bool,
    typer.Option(
        "--public/--no-public",
        help="Give the database an address on the internet, over TLS and behind its password.",
    ),
]


@database_app.command("list", help="List workspace databases.")
def database_list(ctx: typer.Context, workspace: WorkspaceOption = None) -> None:
    client = workspace_databases(workspace=workspace)
    databases = [
        item
        for page in pages(lambda cursor: client.list_databases(cursor=cursor))
        for item in page.databases
    ]
    rows = [
        [
            item.name,
            _engine(item),
            item.size,
            _disk(item),
            status_text(item),
            timestamp(item.created_at),
        ]
        for item in databases
    ]
    emit(
        ctx,
        payload=[item.model_dump(mode="json") for item in databases],
        view=table("Databases", ["name", "engine", "size", "disk", "status", "created"], rows),
    )


@database_app.command(
    "options", help="Show whether the workspace can have databases, and what one can be."
)
def database_options(ctx: typer.Context, workspace: WorkspaceOption = None) -> None:
    options = workspace_databases(workspace=workspace).get_options()
    volume = options.volume
    rows: dict[str, JsonValue] = {
        "available": "yes" if options.available else "no",
        "sizes": [
            f"{item.name}: {cpus(item.cpu_millis)}, {_gibibytes(item.memory_bytes)}, "
            f"about {_dollars(item.monthly_nanos)} a month, "
            f"{_dollars(item.high_availability_monthly_nanos)} with high availability"
            for item in options.sizes
        ],
        "engines": [
            f"{item.engine.value} {item.major_version}, port {item.port}"
            for item in options.engines
        ],
        "disk": f"{volume.min_gib}Gi to {volume.max_gib}Gi, {volume.default_gib}Gi when unset",
    }
    rule = volume.auto_grow
    rows["disk auto growth"] = (
        f"at {rule.at_percent}% full, by {rule.step_percent}% of its size and at least "
        f"{rule.step_min_gib}Gi, up to its limit, once in {rule.wait_hours} hours"
    )
    rows["high availability"] = "a standby in another zone, with --high-availability"
    emit(
        ctx,
        payload=options.model_dump(mode="json"),
        view=result_card(
            rows,
            title="Database options",
            message=options.unavailable_message or "",
        ),
    )


@database_app.command("create", help="Create a database.")
def database_create(
    ctx: typer.Context,
    name: str,
    engine: Annotated[api.DatabaseEngine, typer.Option("--engine", help="postgres or valkey.")],
    size: SizeOption = DEFAULT_DATABASE_SIZE,
    disk: Annotated[
        str | None,
        typer.Option(
            "--disk", help="Disk size in whole Gi; unset, `database options` shows the default."
        ),
    ] = None,
    cache: Annotated[
        bool, typer.Option("--cache", help="A Valkey cache: no disk, empty after a restart.")
    ] = False,
    high_availability: HighAvailabilityOption = False,
    public: PublicOption = False,
    wait: WaitOption = False,
    workspace: WorkspaceOption = None,
) -> None:
    request = database_request(
        name,
        size,
        engine=engine.value,
        mode="cache" if cache else None,
        volume_gib=_volume_gib(disk, cache=cache),
        high_availability=high_availability,
        public=public,
    )
    client = workspace_databases(workspace=workspace)
    database = create_database(client, request)
    if wait:
        database = wait_ready(client, database, terminal=Terminal())
    emit(
        ctx,
        payload=database.model_dump(mode="json"),
        view=notice_card(
            f"Created {database.name}; it is {status_text(database)}.",
            hint=_reach(database),
            tone="success",
        ),
    )


@database_app.command("get", help="Show a database's status, size, nodes and credentials.")
def database_get(ctx: typer.Context, name: str, workspace: WorkspaceOption = None) -> None:
    client = workspace_databases(workspace=workspace)
    database = client.get_database(_named(client, name).id)
    credentials = client.all_credentials(database.id)
    emit(
        ctx,
        payload={
            **database.model_dump(mode="json"),
            "credentials": [item.model_dump(mode="json") for item in credentials],
        },
        view=Group(
            result_card(
                {
                    "status": status_text(database),
                    "engine": _engine(database),
                    "size": database.size,
                    "cpu": cpus(database.cpu_millis),
                    "memory": _gibibytes(database.memory_bytes),
                    "disk": _disk(database),
                    **_replication(database),
                    **_public_addresses(database),
                    "created": timestamp(database.created_at),
                },
                title=f"{client.workspace}/{database.name}",
                message=database.status.message or "",
            ),
            _credential_table(credentials),
        ),
    )


@database_app.command("url", help="Print a credential's URL on the internet.")
def database_url(
    ctx: typer.Context,
    name: str,
    credential: Annotated[
        str, typer.Option("--credential", help="The credential; unset, the default one.")
    ] = "default",
    read: Annotated[bool, typer.Option("--read", help="The URL of the read address.")] = False,
    workspace: WorkspaceOption = None,
) -> None:
    client = workspace_databases(workspace=workspace)
    database = _named(client, name)
    found = client.get_credential(database.id, credential)
    if found.url_secret is None:
        raise ClientError(
            f"{database.name} is not public, so only workloads that list it in databases= "
            "reach it, and they receive its URL as a secret.",
            type="not_public",
            title="Database not public",
            hint=f"`lazycloud database update {database.name} --public` gives it a URL "
            "on the internet.",
        )
    secret = found.read_url_secret if read else found.url_secret
    if secret is None:
        raise ClientError(
            f"{database.name} has no high availability, so it has no read address.",
            type="not_found",
            title="No read address",
            hint=f"`lazycloud database update {database.name} --high-availability` gives it one.",
        )
    url = client.api.get_secret_value(client.workspace, secret).value
    if json_output_enabled(ctx):
        print_json_line(
            {"database": database.name, "credential": found.name, "read": read, "url": url},
            file=sys.stdout,
        )
        return
    write_stream(f"{url}\n")
    if database.engine is api.DatabaseEngine.valkey:
        host = database.public_read_host if read else database.public_host
        write_stream(f"valkey-cli and redis-cli also need `--sni {host}`.\n", error=True)


@database_app.command("start", help="Run a stopped database again.")
def database_start(
    ctx: typer.Context, name: str, wait: WaitOption = False, workspace: WorkspaceOption = None
) -> None:
    client = workspace_databases(workspace=workspace)
    database = client.start_database(_named(client, name).id)
    if wait:
        database = wait_ready(client, database, terminal=Terminal())
    _changed(ctx, database, f"{'Started' if wait else 'Starting'} {database.name}")


@database_app.command("stop", help="Stop a database and keep its disk and backups.")
def database_stop(ctx: typer.Context, name: str, workspace: WorkspaceOption = None) -> None:
    client = workspace_databases(workspace=workspace)
    database = client.stop_database(_named(client, name).id)
    _changed(ctx, database, f"Stopping {database.name}")


@database_app.command("resize", help="Move a database to another size; its engine restarts.")
def database_resize(
    ctx: typer.Context, name: str, size: str, workspace: WorkspaceOption = None
) -> None:
    client = workspace_databases(workspace=workspace)
    database = client.update_database(_named(client, name).id, api.UpdateDatabaseRequest(size=size))
    _changed(ctx, database, f"Resizing {database.name} to {database.size}")


@database_app.command("grow", help="Grow a database's disk while it runs.")
def database_grow(
    ctx: typer.Context, name: str, disk: str, workspace: WorkspaceOption = None
) -> None:
    volume_gib = _volume_gib(disk)
    client = workspace_databases(workspace=workspace)
    database = client.update_database(
        _named(client, name).id, api.UpdateDatabaseRequest(volume_gib=volume_gib)
    )
    _changed(ctx, database, f"Growing the disk of {database.name} to {volume_gib}Gi")


@database_app.command(
    "update",
    help="Turn a database's high availability or disk auto growth on or off, "
    "or open or close its public address.",
)
def database_update(
    ctx: typer.Context,
    name: str,
    high_availability: Annotated[
        bool | None,
        typer.Option(
            "--high-availability/--no-high-availability",
            help="Add a standby in another availability zone, or remove it.",
        ),
    ] = None,
    public: Annotated[
        bool | None,
        typer.Option(
            "--public/--no-public", help="Open or close the database's address on the internet."
        ),
    ] = None,
    disk_limit: Annotated[
        str | None,
        typer.Option(
            "--disk-limit",
            help="Let the disk grow by itself as it fills, never past this size in whole Gi.",
        ),
    ] = None,
    no_auto_grow: Annotated[
        bool, typer.Option("--no-auto-grow", help="Stop the disk growing by itself.")
    ] = False,
    workspace: WorkspaceOption = None,
) -> None:
    try:
        request = database_update_request(
            high_availability=high_availability,
            public=public,
            auto_grow=False if no_auto_grow else None,
            disk_limit=disk_limit,
        )
    except ValueError as exc:
        raise typer.BadParameter(str(exc)) from None
    client = workspace_databases(workspace=workspace)
    database = client.update_database(_named(client, name).id, request)
    changes: list[str] = []
    if high_availability is not None:
        changes.append(
            "turning high availability on" if high_availability else "turning high availability off"
        )
    if public is not None:
        changes.append("opening its public address" if public else "closing its public address")
    if request.volume_auto_grow_limit_gib is not None:
        changes.append(f"turning disk auto growth on up to {request.volume_auto_grow_limit_gib}Gi")
    elif no_auto_grow:
        changes.append("turning disk auto growth off")
    _changed(ctx, database, f"Changing {database.name}, {' and '.join(changes)}")


@database_app.command("delete", help="Delete a database, its secrets and its disk.")
def database_delete(
    ctx: typer.Context,
    name: str,
    yes: Annotated[bool, typer.Option("--yes", "-y", help="Skip confirmation.")] = False,
    final_backup: Annotated[
        bool,
        typer.Option(
            "--final-backup/--no-final-backup",
            help="Back the database up before its disk goes; without it every backup goes too.",
        ),
    ] = True,
    workspace: WorkspaceOption = None,
) -> None:
    confirm_destructive(
        ctx,
        subject=f"database delete `{name}`",
        consequence=(
            "Deleting this database removes its data and its secrets; a final backup is kept."
            if final_backup
            else "Deleting this database removes its data, its secrets and every backup of it."
        ),
        yes=yes,
    )
    client = workspace_databases(workspace=workspace)
    deletion = client.delete_database(_named(client, name).id, final_backup=final_backup)
    kept = deletion.final_backup_id or deletion.kept_backup_id
    emit(
        ctx,
        payload={"name": name, "deleted": True, **deletion.model_dump(mode="json")},
        view=notice_card(
            f"Deleted {name}." + (f" Backup {kept} is kept." if kept else ""),
            tone="success",
        ),
    )


@database_app.command("logs", help="Show what a database's engine wrote.")
def database_logs(
    ctx: typer.Context,
    name: str,
    lines: Annotated[
        int, typer.Option("--lines", "-n", min=1, max=1000, help="Display the last N lines.")
    ] = 250,
    show_timestamp: Annotated[
        bool, typer.Option("--show-timestamp", help="Include log timestamps.")
    ] = False,
    follow: Annotated[bool, typer.Option("--follow", "-f", help="Follow new logs.")] = False,
    max_events: Annotated[
        int, typer.Option("--max-events", min=0, help="Stop after N streamed log events.")
    ] = 0,
    workspace: WorkspaceOption = None,
) -> None:
    client = workspace_databases(workspace=workspace)
    database = _named(client, name).id
    print_logs(
        ctx,
        partial(client.stream_database_logs, database),
        lines=lines,
        show_timestamp=show_timestamp,
        follow=follow,
        max_events=max_events,
    )


@credential_app.command("list", help="List a database's credentials, the default first.")
def credential_list(ctx: typer.Context, name: str, workspace: WorkspaceOption = None) -> None:
    client = workspace_databases(workspace=workspace)
    credentials = client.all_credentials(_named(client, name).id)
    emit(
        ctx,
        payload=[item.model_dump(mode="json") for item in credentials],
        view=_credential_table(credentials),
    )


@credential_app.command("create", help="Add a user with a password of its own.")
def credential_create(
    ctx: typer.Context,
    name: str,
    credential: str,
    access: Annotated[
        api.DatabaseCredentialAccess,
        typer.Option("--access", help="What the user may do: admin, read_write or read_only."),
    ] = api.DatabaseCredentialAccess.CredentialReadWrite,
    workspace: WorkspaceOption = None,
) -> None:
    try:
        request = credential_request(credential, access.value)
    except ValueError as exc:
        raise typer.BadParameter(str(exc)) from None
    client = workspace_databases(workspace=workspace)
    database = _named(client, name)
    created = client.create_credential(database.id, request)
    emit(
        ctx,
        payload=created.model_dump(mode="json"),
        view=notice_card(
            f"Created {created.name} on {database.name} with {created.access.value} access.",
            hint=_reach(database, created.name),
            tone="success",
        ),
    )


@credential_app.command("rotate", help="Give a credential a new password; sessions stay open.")
def credential_rotate(
    ctx: typer.Context,
    name: str,
    credential: Annotated[
        str, typer.Argument(help="The credential; unset, the default one.")
    ] = "default",
    workspace: WorkspaceOption = None,
) -> None:
    client = workspace_databases(workspace=workspace)
    rotation = client.rotate_credential(_named(client, name).id, credential)
    restarted = [
        f"{item.app}/{item.kind.value}/{item.name}" for item in rotation.restarted_workloads
    ]
    emit(
        ctx,
        payload=rotation.model_dump(mode="json"),
        view=notice_card(
            f"Rotated {rotation.credential.name} of {name}."
            + (
                f" The containers of {', '.join(restarted)} restart once the database takes it."
                if restarted
                else " No workload receives it."
            ),
            tone="success",
        ),
    )


@credential_app.command("delete", help="Remove a credential and end its sessions.")
def credential_delete(
    ctx: typer.Context,
    name: str,
    credential: str,
    yes: Annotated[bool, typer.Option("--yes", "-y", help="Skip confirmation.")] = False,
    workspace: WorkspaceOption = None,
) -> None:
    confirm_destructive(
        ctx,
        subject=f"database credential delete `{name}` `{credential}`",
        consequence="Clients signed in as this credential are disconnected and its secrets go.",
        yes=yes,
    )
    client = workspace_databases(workspace=workspace)
    client.delete_credential(_named(client, name).id, credential)
    emit(
        ctx,
        payload={"database": name, "name": credential, "deleted": True},
        view=notice_card(f"Deleted {credential} of {name}.", tone="success"),
    )


@backup_app.command("list", help="List backups, those of deleted databases included.")
def backup_list(
    ctx: typer.Context,
    name: Annotated[str | None, typer.Argument(help="Only this database's backups.")] = None,
    workspace: WorkspaceOption = None,
) -> None:
    client = workspace_databases(workspace=workspace)
    database = _named(client, name).id if name is not None else None
    backups = [
        item
        for page in pages(lambda cursor: client.list_backups(database=database, cursor=cursor))
        for item in page.backups
    ]
    rows = [
        [
            item.database_name,
            item.state.value,
            timestamp(item.taken_at),
            "" if item.billed_bytes is None else _binary_size(item.billed_bytes),
            str(item.id),
        ]
        for item in backups
    ]
    emit(
        ctx,
        payload=[item.model_dump(mode="json") for item in backups],
        view=table("Backups", ["database", "state", "taken", "size", "id"], rows),
    )


@backup_app.command("create", help="Take a backup of a database now.")
def backup_create(ctx: typer.Context, name: str, workspace: WorkspaceOption = None) -> None:
    client = workspace_databases(workspace=workspace)
    backup = client.create_backup(_named(client, name).id)
    emit(
        ctx,
        payload=backup.model_dump(mode="json"),
        view=notice_card(f"Taking backup {backup.id} of {name}.", tone="success"),
    )


@backup_app.command("delete", help="Delete a backup.")
def backup_delete(
    ctx: typer.Context,
    backup_id: str,
    yes: Annotated[bool, typer.Option("--yes", "-y", help="Skip confirmation.")] = False,
    workspace: WorkspaceOption = None,
) -> None:
    backup = parse_id(backup_id, "BACKUP_ID")
    confirm_destructive(
        ctx,
        subject=f"database backup delete `{backup}`",
        consequence="A deleted backup cannot be restored.",
        yes=yes,
    )
    workspace_databases(workspace=workspace).delete_backup(backup)
    emit(
        ctx,
        payload={"id": str(backup), "deleted": True},
        view=notice_card(f"Deleted {backup}.", tone="success"),
    )


@backup_app.command("restore", help="Create a new database from a backup.")
def backup_restore(
    ctx: typer.Context,
    backup_id: str,
    name: Annotated[str, typer.Argument(help="Name of the new database.")],
    size: SizeOption = DEFAULT_DATABASE_SIZE,
    disk: Annotated[
        str | None,
        typer.Option("--disk", help="Disk size in whole Gi; at least the backup's data."),
    ] = None,
    high_availability: HighAvailabilityOption = False,
    public: PublicOption = False,
    workspace: WorkspaceOption = None,
) -> None:
    request = database_request(
        name,
        size,
        volume_gib=_volume_gib(disk),
        restore_from=parse_id(backup_id, "BACKUP_ID"),
        high_availability=high_availability,
        public=public,
    )
    database = create_database(workspace_databases(workspace=workspace), request)
    emit(
        ctx,
        payload=database.model_dump(mode="json"),
        view=notice_card(
            f"Restoring into {database.name}; it is {status_text(database)}.", tone="success"
        ),
    )


def _named(client: DatabasesClient, name: str) -> api.Database:
    database = client.find_database(name)
    if database is None:
        raise ClientError(
            f"database not found: {name}",
            type="not_found",
            title="Database not found",
            hint="`lazycloud database list` shows the workspace's databases.",
        )
    return database


def _changed(ctx: typer.Context, database: api.Database, change: str) -> None:
    emit(
        ctx,
        payload=database.model_dump(mode="json"),
        view=notice_card(f"{change}; it is {status_text(database)}.", tone="success"),
    )


def _volume_gib(disk: str | None, *, cache: bool = False) -> int | None:
    try:
        return database_volume_gib(disk, cache=cache)
    except ValueError as exc:
        raise typer.BadParameter(str(exc)) from None


def _engine(database: api.Database) -> str:
    engine = f"{database.engine.value} {database.major_version}"
    return f"{engine} cache" if database.mode is api.DatabaseMode.cache else engine


def _disk(database: api.Database) -> str:
    volume = database.volume
    if volume is None:
        return ""
    parts = [f"{volume.size_gib}Gi"]
    if volume.target_gib > volume.size_gib:
        parts.append(f"growing to {volume.target_gib}Gi")
    if volume.used_bytes is not None:
        parts.append(f"{_binary_size(volume.used_bytes)} used")
    if volume.auto_grow_limit_gib is not None:
        parts.append(f"grows by itself to {volume.auto_grow_limit_gib}Gi")
    return ", ".join(parts)


def _replication(database: api.Database) -> dict[str, JsonValue]:
    if not database.high_availability:
        return {"high availability": "off"}
    rows: dict[str, JsonValue] = {"high availability": "on"}
    if database.sync_state is not None:
        rows["sync state"] = database.sync_state.value
    nodes: dict[str, JsonValue] = {}
    for node in database.nodes or []:
        state = [node.phase.value]
        if node.zone:
            state.append(node.zone)
        if node.streaming is not None:
            state.append("streaming" if node.streaming else "not streaming")
        if node.lag_bytes is not None:
            state.append(f"{_binary_size(node.lag_bytes)} behind")
        role = node.role.value
        nodes[f"{role} {len(nodes) + 1}" if role in nodes else role] = ", ".join(state)
    if nodes:
        rows["nodes"] = nodes
    return rows


def _public_addresses(database: api.Database) -> dict[str, str]:
    if not database.public_host:
        return {"public": "no"}
    rows = {"public address": _public(database.public_host, database.public_port)}
    if database.public_read_host:
        rows["public read address"] = _public(database.public_read_host, database.public_port)
    return rows


def _reach(database: api.Database, credential: str = "default") -> str:
    option = "" if credential == "default" else f" --credential {credential}"
    if database.public:
        return f"`lazycloud database url {database.name}{option}` prints its URL."
    return (
        "Only workloads that list it in databases= reach it; "
        f"`lazycloud database update {database.name} --public` gives it a URL on the internet."
    )


def _credential_table(credentials: list[api.DatabaseCredential]) -> RenderableType:
    rows = [
        [item.name, item.access.value, item.state.value, timestamp(item.rotated_at)]
        for item in credentials
    ]
    return table("Credentials", ["name", "access", "state", "rotated"], rows)


def _public(host: str, port: int | None) -> str:
    return host if port is None else f"{host}:{port}"


def _binary_size(size_bytes: int) -> str:
    size = float(size_bytes)
    for unit in ("B", "KiB", "MiB"):
        if size < 1024:
            return f"{size:.0f} {unit}" if unit == "B" else f"{size:.1f} {unit}"
        size /= 1024
    return f"{size:.1f} GiB"


def _dollars(nanos: int) -> str:
    return f"${nanos / 1_000_000_000:,.0f}"


def _gibibytes(size_bytes: int) -> str:
    gibibytes = size_bytes / 1024**3
    return f"{int(gibibytes) if gibibytes.is_integer() else round(gibibytes, 1)}Gi"
