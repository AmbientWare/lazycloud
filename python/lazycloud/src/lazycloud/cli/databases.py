from __future__ import annotations

from functools import partial
from typing import Annotated

import typer

from lazycloud._terminal.cards import notice_card, result_card
from lazycloud._terminal.formatting import cpus, timestamp
from lazycloud.abstractions.database import (
    DEFAULT_DATABASE_SIZE,
    create_database,
    database_request,
    database_volume_gib,
    status_text,
    wait_ready,
)
from lazycloud.cli.components.errors import ClientError
from lazycloud.cli.components.ids import parse_id
from lazycloud.cli.components.output import emit, table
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

WorkspaceOption = Annotated[str | None, typer.Option("--workspace")]
SizeOption = Annotated[
    str, typer.Option("--size", help="A size from `lazycloud database options`.")
]
WaitOption = Annotated[
    bool, typer.Option("--wait", help="Wait until the database is ready or has failed.")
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
    emit(
        ctx,
        payload=options.model_dump(mode="json"),
        view=result_card(
            {
                "available": "yes" if options.available else "no",
                "sizes": [
                    f"{item.name}: {cpus(item.cpu_millis)}, {_gibibytes(item.memory_bytes)}"
                    for item in options.sizes
                ],
                "engines": [
                    f"{item.engine.value} {item.major_version}, port {item.port}"
                    for item in options.engines
                ],
                "disk": (
                    f"{volume.min_gib}Gi to {volume.max_gib}Gi, {volume.default_gib}Gi when unset"
                ),
            },
            title="Database options",
            message=options.unavailable_message or "",
        ),
    )


@database_app.command("create", help="Create a database on its own machine.")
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
    wait: WaitOption = False,
    workspace: WorkspaceOption = None,
) -> None:
    request = database_request(
        name,
        size,
        engine=engine.value,
        mode="cache" if cache else None,
        volume_gib=_volume_gib(disk, cache=cache),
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
            hint=f"Workloads read its URL from the secret {database.connection.url_secret}.",
            tone="success",
        ),
    )


@database_app.command("get", help="Show a database's status, size and connection.")
def database_get(ctx: typer.Context, name: str, workspace: WorkspaceOption = None) -> None:
    client = workspace_databases(workspace=workspace)
    database = _named(client, name)
    connection = database.connection
    emit(
        ctx,
        payload=database.model_dump(mode="json"),
        view=result_card(
            {
                "status": status_text(database),
                "engine": _engine(database),
                "size": database.size,
                "cpu": cpus(database.cpu_millis),
                "memory": _gibibytes(database.memory_bytes),
                "disk": _disk(database),
                "address": f"{connection.host}:{connection.port}",
                "url secret": connection.url_secret,
                "password secret": connection.password_secret,
                "created": timestamp(database.created_at),
            },
            title=f"{client.workspace}/{database.name}",
            message=database.status.message or "",
        ),
    )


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
        [item.database_name, item.state.value, timestamp(item.taken_at), str(item.id)]
        for item in backups
    ]
    emit(
        ctx,
        payload=[item.model_dump(mode="json") for item in backups],
        view=table("Backups", ["database", "state", "taken", "id"], rows),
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
    workspace: WorkspaceOption = None,
) -> None:
    request = database_request(
        name, size, volume_gib=_volume_gib(disk), restore_from=parse_id(backup_id, "BACKUP_ID")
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
    if volume.target_gib > volume.size_gib:
        return f"{volume.size_gib}Gi, growing to {volume.target_gib}Gi"
    return f"{volume.size_gib}Gi"


def _gibibytes(size_bytes: int) -> str:
    gibibytes = size_bytes / 1024**3
    return f"{int(gibibytes) if gibibytes.is_integer() else round(gibibytes, 1)}Gi"
