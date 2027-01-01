from __future__ import annotations

import sys
from functools import partial
from typing import Annotated

import typer
from pydantic import JsonValue
from rich.console import Group, RenderableType

from lazycloud._shared.resources import binary_size
from lazycloud._terminal.cards import notice_card, result_card
from lazycloud._terminal.formatting import cpus, dollars, timestamp
from lazycloud.abstractions.database import (
    DEFAULT_DATABASE_SIZE,
    create_database,
    credential_request,
    database_request,
    database_update_request,
    requested_disk_gib,
    status_text,
    wait_ready,
)
from lazycloud.cli.components.errors import ClientError
from lazycloud.cli.components.ids import parse_id
from lazycloud.cli.components.options import (
    DEFAULT_TAIL,
    FollowOption,
    TailOption,
    TimestampsOption,
    WorkspaceOption,
    YesOption,
    wait_option,
)
from lazycloud.cli.components.output import (
    emit,
    emit_deleted,
    emit_list,
    json_output_enabled,
    print_json_line,
    table,
    write_stream,
)
from lazycloud.cli.components.prompts import confirm_destructive
from lazycloud.cli.logs import print_logs
from lazycloud.clients.api import pages
from lazycloud.clients.databases import DatabasesClient
from lazycloud.contracts import api
from lazycloud.control import databases_client
from lazycloud.exceptions import ApiConnectionError, ApiError
from lazycloud.terminal import Terminal

database_app = typer.Typer(help="Manage databases.")
backup_app = typer.Typer(help="Manage database backups.")
database_app.add_typer(backup_app, name="backup")
credential_app = typer.Typer(help="Manage the credentials a database's clients sign in with.")
database_app.add_typer(credential_app, name="credential")

SizeOption = Annotated[
    str, typer.Option("--size", help="A size from `lazycloud database options`.")
]
DiskLimitOption = Annotated[
    str | None,
    typer.Option(
        "--disk-limit",
        help="Let the disk grow by itself as it fills, never past this size in whole Gi.",
    ),
]
WaitOption = Annotated[bool, wait_option(help="Wait until the database is ready or has failed.")]
DatabaseArgument = Annotated[str, typer.Argument(metavar="DATABASE", help="Name of the database.")]
CredentialArgument = Annotated[
    str, typer.Argument(metavar="CREDENTIAL", help="Name of the credential.")
]
BackupIdArgument = Annotated[str, typer.Argument(metavar="BACKUP_ID", help="ID of the backup.")]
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
    client = databases_client(workspace)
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
    columns = ["name", "engine", "size", "disk", "status", "created"]
    emit_list(ctx, databases, table("Databases", columns, rows))


def _monthly(nanos: int) -> str:
    return dollars(nanos, places=0 if nanos >= 10_000_000_000 else 2)


@database_app.command(
    "options", help="Show whether the workspace can have databases, and what one can be."
)
def database_options(ctx: typer.Context, workspace: WorkspaceOption = None) -> None:
    options = databases_client(workspace).get_options()
    disk = options.disk
    rows: dict[str, JsonValue] = {
        "available": "yes" if options.available else "no",
        "sizes": [
            f"{item.name}: {cpus(item.cpu_millis)}, {binary_size(item.memory_bytes)}, "
            f"about {_monthly(item.monthly_nanos)} a month, "
            f"{_monthly(item.high_availability_monthly_nanos)} with high availability"
            for item in options.sizes
        ],
        "engines": [
            f"{item.engine.value} {item.major_version}, port {item.port}"
            for item in options.engines
        ],
        "disk": f"{disk.min_gib}Gi to {disk.max_gib}Gi, {disk.default_gib}Gi when unset",
    }
    rule = disk.auto_grow
    rows["disk auto growth"] = (
        f"at {rule.at_percent}% full, by {rule.step_percent}% of its size and at least "
        f"{rule.step_min_gib}Gi, up to its limit, once in {rule.wait_hours} hours"
    )
    rows["high availability"] = "a standby in another availability zone, with --high-availability"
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
    name: Annotated[str, typer.Argument(metavar="NAME", help="Name of the new database.")],
    engine: Annotated[api.DatabaseEngine, typer.Option("--engine", help="postgres or valkey.")],
    size: SizeOption = DEFAULT_DATABASE_SIZE,
    disk: Annotated[
        str | None,
        typer.Option(
            "--disk", help="Disk size in whole Gi; unset, `database options` shows the default."
        ),
    ] = None,
    disk_limit: DiskLimitOption = None,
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
        disk_gib=_disk_gib(disk, cache=cache),
        high_availability=high_availability,
        public=public,
    )
    growth = _disk_growth(disk_limit, cache=cache)
    client = databases_client(workspace)
    database = create_database(client, request)
    if growth is not None:
        try:
            database = client.update_database(database.id, growth)
        except (ApiError, ApiConnectionError) as exc:
            raise ClientError(
                f"Created {name}, but its disk does not grow by itself: {exc}",
                type="disk_limit_not_set",
                title="Disk limit not set",
                hint=f"Set it with `lazycloud database update {name} --disk-limit SIZE`.",
            ) from exc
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


@database_app.command("show", help="Show a database's status, size, nodes and credentials.")
def database_show(
    ctx: typer.Context, name: DatabaseArgument, workspace: WorkspaceOption = None
) -> None:
    client = databases_client(workspace)
    database = client.get_database(_named(client, name).id)
    credentials = list(client.all_credentials(database.id))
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
                    "memory": binary_size(database.memory_bytes),
                    "disk": _disk(database),
                    **_replication(database),
                    **_public_addresses(database),
                    "created": timestamp(database.created_at),
                },
                title=f"{client.workspace}/{database.name}",
                message="\n".join(
                    filter(None, (database.status.message, database.upgrade_failure))
                ),
            ),
            _credential_table(credentials),
        ),
    )


@database_app.command("url", help="Print a credential's URL on the internet.")
def database_url(
    ctx: typer.Context,
    name: DatabaseArgument,
    credential: CredentialArgument = "default",
    read: Annotated[bool, typer.Option("--read", help="The URL of the read address.")] = False,
    workspace: WorkspaceOption = None,
) -> None:
    client = databases_client(workspace)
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


@database_app.command("start", help="Run a stopped database again.")
def database_start(
    ctx: typer.Context,
    name: DatabaseArgument,
    wait: WaitOption = False,
    workspace: WorkspaceOption = None,
) -> None:
    client = databases_client(workspace)
    database = client.start_database(_named(client, name).id)
    if wait:
        database = wait_ready(client, database, terminal=Terminal())
    _changed(ctx, database, f"{'Started' if wait else 'Starting'} {database.name}")


@database_app.command("stop", help="Stop a database and keep its disk and backups.")
def database_stop(
    ctx: typer.Context, name: DatabaseArgument, workspace: WorkspaceOption = None
) -> None:
    client = databases_client(workspace)
    database = client.stop_database(_named(client, name).id)
    _changed(ctx, database, f"Stopping {database.name}")


@database_app.command(
    "update", help="Change a database's size, disk, availability, address or version."
)
def database_update(
    ctx: typer.Context,
    name: DatabaseArgument,
    size: Annotated[
        str | None,
        typer.Option(
            "--size", help="Another size from `lazycloud database options`; the engine restarts."
        ),
    ] = None,
    disk: Annotated[
        str | None,
        typer.Option("--disk", help="Grow the disk to this size in whole Gi while it runs."),
    ] = None,
    disk_limit: DiskLimitOption = None,
    no_auto_grow: Annotated[
        bool, typer.Option("--no-auto-grow", help="Stop the disk growing by itself.")
    ] = False,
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
    major_version: Annotated[
        int | None,
        typer.Option(
            "--major-version",
            help="Upgrade to this version from `lazycloud database options`, on its own; "
            "the database is down while its data is backed up and converted, and a cache "
            "starts empty.",
        ),
    ] = None,
    workspace: WorkspaceOption = None,
) -> None:
    if no_auto_grow and disk_limit is not None:
        raise typer.BadParameter("choose only one of --disk-limit or --no-auto-grow")
    changed = (size, disk, disk_limit, high_availability, public, major_version)
    if changed == (None,) * len(changed) and not no_auto_grow:
        raise typer.BadParameter(
            "nothing to change; give --size, --disk, --disk-limit, --no-auto-grow, "
            "--high-availability, --public or --major-version"
        )
    try:
        request = database_update_request(
            size=size,
            disk=disk,
            disk_limit="" if no_auto_grow else disk_limit,
            high_availability=high_availability,
            public=public,
            major_version=major_version,
        )
    except ValueError as exc:
        raise typer.BadParameter(str(exc)) from None
    client = databases_client(workspace)
    before = _named(client, name)
    database = client.update_database(before.id, request)
    changes: list[str] = []
    if size is not None and size != before.size:
        changes.append(f"moving it to {size}, which restarts its engine")
    if disk is not None:
        changes.append(f"growing its disk to {request.disk_gib}Gi")
    if request.disk_auto_grow_limit_gib is not None:
        changes.append(f"letting its disk grow by itself to {request.disk_auto_grow_limit_gib}Gi")
    elif no_auto_grow:
        changes.append("stopping its disk growing by itself")
    if high_availability is not None:
        changes.append(
            "turning high availability on" if high_availability else "turning high availability off"
        )
    if public is not None:
        changes.append("opening its public address" if public else "closing its public address")
    if major_version is not None and major_version != before.major_version:
        changes.append(f"upgrading it to {before.engine.value} {major_version}")
    _changed(ctx, database, f"Changing {database.name}: {', '.join(changes) or 'nothing to do'}")


@database_app.command("delete", help="Delete a database, its secrets and its disk.")
def database_delete(
    ctx: typer.Context,
    name: DatabaseArgument,
    yes: YesOption = False,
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
            "This removes the database and its secrets. A final backup replaces earlier backups, "
            "except one from before an unfinished upgrade. "
            "A lost disk keeps only the latest available backup. Caches have no backup."
            if final_backup
            else "This removes the database, its secrets and every backup."
        ),
        yes=yes,
    )
    client = databases_client(workspace)
    deletion = client.delete_database(_named(client, name).id, final_backup=final_backup)
    kept = [str(b) for b in (deletion.final_backup_id, deletion.kept_backup_id) if b]
    emit_deleted(
        ctx,
        name,
        key="name",
        notice=f"Deleted {name}." + "".join(f" Backup {backup} is kept." for backup in kept),
        **deletion.model_dump(mode="json"),
    )


@database_app.command("logs", help="Print what a database's engine wrote.")
def database_logs(
    ctx: typer.Context,
    name: DatabaseArgument,
    tail: TailOption = DEFAULT_TAIL,
    follow: FollowOption = False,
    timestamps: TimestampsOption = False,
    workspace: WorkspaceOption = None,
) -> None:
    client = databases_client(workspace)
    database = _named(client, name).id
    stream = partial(client.stream_database_logs, database)
    print_logs(ctx, stream, tail=tail, follow=follow, timestamps=timestamps)


@credential_app.command("list", help="List a database's credentials, the default first.")
def credential_list(
    ctx: typer.Context, name: DatabaseArgument, workspace: WorkspaceOption = None
) -> None:
    client = databases_client(workspace)
    credentials = list(client.all_credentials(_named(client, name).id))
    emit_list(ctx, credentials, _credential_table(credentials))


@credential_app.command("create", help="Create a credential with a password of its own.")
def credential_create(
    ctx: typer.Context,
    name: DatabaseArgument,
    credential: CredentialArgument,
    access: Annotated[
        api.DatabaseCredentialAccess,
        typer.Option("--access", help="What it may do: admin, read_write or read_only."),
    ] = api.DatabaseCredentialAccess.read_write,
    workspace: WorkspaceOption = None,
) -> None:
    try:
        request = credential_request(credential, access.value)
    except ValueError as exc:
        raise typer.BadParameter(str(exc)) from None
    client = databases_client(workspace)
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
    name: DatabaseArgument,
    credential: CredentialArgument = "default",
    workspace: WorkspaceOption = None,
) -> None:
    client = databases_client(workspace)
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


@credential_app.command("delete", help="Delete a credential and end its sessions.")
def credential_delete(
    ctx: typer.Context,
    name: DatabaseArgument,
    credential: CredentialArgument,
    yes: YesOption = False,
    workspace: WorkspaceOption = None,
) -> None:
    confirm_destructive(
        ctx,
        subject=f"database credential delete `{name}` `{credential}`",
        consequence="Clients signed in as this credential are disconnected and its secrets go.",
        yes=yes,
    )
    client = databases_client(workspace)
    client.delete_credential(_named(client, name).id, credential)
    emit_deleted(
        ctx, credential, key="name", notice=f"Deleted {credential} of {name}.", database=name
    )


@backup_app.command("list", help="List backups, those of deleted databases included.")
def backup_list(
    ctx: typer.Context,
    name: Annotated[
        str | None,
        typer.Argument(metavar="DATABASE", help="Only this database's backups."),
    ] = None,
    workspace: WorkspaceOption = None,
) -> None:
    client = databases_client(workspace)
    database = _named(client, name).id if name is not None else None
    backups = [
        item
        for page in pages(lambda cursor: client.list_backups(database=database, cursor=cursor))
        for item in page.backups
    ]
    rows = [
        [
            item.database_name,
            item.kind.value,
            f"{item.engine.value} {item.major_version}",
            item.state.value,
            timestamp(item.created_at),
            "" if item.data_bytes is None else binary_size(item.data_bytes),
            item.id,
        ]
        for item in backups
    ]
    emit_list(
        ctx,
        backups,
        table("Backups", ["database", "kind", "engine", "status", "taken", "size", "id"], rows),
    )


@backup_app.command("create", help="Take a backup of a database now.")
def backup_create(
    ctx: typer.Context, name: DatabaseArgument, workspace: WorkspaceOption = None
) -> None:
    client = databases_client(workspace)
    backup = client.create_backup(_named(client, name).id)
    emit(
        ctx,
        payload=backup.model_dump(mode="json"),
        view=notice_card(f"Taking backup {backup.id} of {name}.", tone="success"),
    )


@backup_app.command("delete", help="Delete a backup.")
def backup_delete(
    ctx: typer.Context,
    backup_id: BackupIdArgument,
    yes: YesOption = False,
    workspace: WorkspaceOption = None,
) -> None:
    backup = parse_id(backup_id, "BACKUP_ID")
    confirm_destructive(
        ctx,
        subject=f"database backup delete `{backup}`",
        consequence="A deleted backup cannot be restored.",
        yes=yes,
    )
    databases_client(workspace).delete_backup(backup)
    emit_deleted(ctx, backup, key="id")


@backup_app.command("restore", help="Create a new database from a backup.")
def backup_restore(
    ctx: typer.Context,
    backup_id: BackupIdArgument,
    name: Annotated[str, typer.Argument(metavar="NAME", help="Name of the new database.")],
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
        disk_gib=_disk_gib(disk),
        restore_from=parse_id(backup_id, "BACKUP_ID"),
        high_availability=high_availability,
        public=public,
    )
    database = create_database(databases_client(workspace), request)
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


def _disk_gib(disk: str | None, *, cache: bool = False) -> int | None:
    try:
        return requested_disk_gib(disk, cache=cache)
    except ValueError as exc:
        raise typer.BadParameter(str(exc)) from None


def _disk_growth(disk_limit: str | None, *, cache: bool) -> api.UpdateDatabaseRequest | None:
    if disk_limit is None:
        return None
    if cache:
        raise typer.BadParameter("a cache has no disk, so --disk-limit cannot be used with --cache")
    try:
        return database_update_request(disk_limit=disk_limit)
    except ValueError as exc:
        raise typer.BadParameter(str(exc)) from None


def _engine(database: api.Database) -> str:
    engine = f"{database.engine.value} {database.major_version}"
    return f"{engine} cache" if database.mode is api.DatabaseMode.cache else engine


def _disk(database: api.Database) -> str:
    disk = database.disk
    if disk is None:
        return ""
    parts = [f"{disk.size_gib}Gi"]
    if disk.target_gib > disk.size_gib:
        parts.append(f"growing to {disk.target_gib}Gi")
    if disk.used_bytes is not None:
        parts.append(f"{binary_size(disk.used_bytes)} used")
    if disk.auto_grow_limit_gib is not None:
        parts.append(f"grows by itself to {disk.auto_grow_limit_gib}Gi")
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
        if node.availability_zone:
            state.append(node.availability_zone)
        if node.streaming is not None:
            state.append("streaming" if node.streaming else "not streaming")
        if node.lag_bytes is not None:
            state.append(f"{binary_size(node.lag_bytes)} behind")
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
    option = "" if credential == "default" else f" {credential}"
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
    return table("Credentials", ["name", "access", "status", "rotated"], rows)


def _public(host: str, port: int | None) -> str:
    return host if port is None else f"{host}:{port}"
