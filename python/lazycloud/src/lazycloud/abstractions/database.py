from __future__ import annotations

import os
import time
from collections.abc import Iterable, Iterator
from dataclasses import dataclass, field
from typing import TYPE_CHECKING, ClassVar, Literal, TypeAlias

from lazycloud._shared.disks import DISK_NAME_PATTERN
from lazycloud._shared.resources import parse_mebibytes
from lazycloud.control import databases_client, valid_request
from lazycloud.exceptions import (
    ConfigurationError,
    DatabaseNotFoundError,
    DatabaseNotListedError,
    DatabaseNotReadyError,
    DatabaseUnavailableError,
)

if TYPE_CHECKING:
    from lazycloud.clients.databases import DatabasesClient
    from lazycloud.contracts import api
    from lazycloud.results import (
        Access,
        CredentialRotation,
        DatabaseBackup,
        DatabaseCredentialInfo,
        DatabaseDeletion,
        DatabaseInfo,
        DatabaseOptions,
        LogEntry,
    )
    from lazycloud.terminal import Terminal

DEFAULT_DATABASE_SIZE = "small"
READY_POLL_SECONDS = 2.0

_GIB_MIB = 1024

AccessName: TypeAlias = Literal["admin", "read_write", "read_only"]


def database_disk_gib(value: str) -> int:
    mib = parse_mebibytes(value)
    if mib < _GIB_MIB or mib % _GIB_MIB:
        raise ValueError(f"database disk size must be whole gibibytes, not {value!r}")
    return mib // _GIB_MIB


def requested_disk_gib(disk: str | None, *, cache: bool = False) -> int | None:
    """The disk a database asks for in whole gibibytes; a cache has none."""
    if cache:
        if disk is not None:
            raise ValueError("a cache has no disk; pass a disk or cache, not both")
        return None
    return None if disk is None else database_disk_gib(disk)


def database_request(
    name: str,
    size: str,
    *,
    engine: str | None = None,
    mode: str | None = None,
    disk_gib: int | None = None,
    restore_from: str | None = None,
    high_availability: bool = False,
    public: bool = False,
) -> api.CreateDatabaseRequest:
    """The request that creates a database; one restored from a backup takes its engine."""
    from lazycloud.contracts.api import (
        CreateDatabaseRequest,
        DatabaseEngine,
        DatabaseMode,
    )

    request = valid_request(CreateDatabaseRequest, name=name, size=size)
    if disk_gib is not None:
        request.disk_gib = disk_gib
    if high_availability:
        request.high_availability = True
    if public:
        request.public = True
    if restore_from is not None:
        request.restore_from = restore_from
        return request
    if engine is not None:
        request.engine = DatabaseEngine(engine)
    if mode is not None:
        request.mode = DatabaseMode(mode)
    return request


def database_update_request(
    *,
    size: str | None = None,
    disk: str | None = None,
    disk_limit: str | None = None,
    high_availability: bool | None = None,
    public: bool | None = None,
    major_version: int | None = None,
) -> api.UpdateDatabaseRequest:
    from lazycloud.contracts.api import UpdateDatabaseRequest

    fields: dict[str, object] = {
        "size": size,
        "disk_gib": None if disk is None else database_disk_gib(disk),
        "high_availability": high_availability,
        "public": public,
        "major_version": major_version,
    }
    if disk_limit is not None:
        fields["disk_auto_grow"] = bool(disk_limit)
        if disk_limit:
            fields["disk_auto_grow_limit_gib"] = database_disk_gib(disk_limit)
    changes = {name: value for name, value in fields.items() if value is not None}
    if not changes:
        raise ValueError(
            "a database update names a size, disk, disk_limit, high_availability, public "
            "or major_version"
        )
    return valid_request(UpdateDatabaseRequest.model_validate, changes)


def status_text(database: api.Database) -> str:
    """The phase, with the reason the server gave for it when there is one."""
    status = database.status
    if status.reason is None:
        return status.phase.value
    return f"{status.phase.value} ({status.reason.value.replace('_', ' ')})"


@dataclass(frozen=True, slots=True)
class _ManagedDatabase:
    """A managed database, named in the workspace.

    A workload that lists it in ``databases=`` receives the default
    credential's secrets `url_secret` and `password_secret` as environment
    variables, which `url` and `password` read;
    ``databases=[db.credential("reporting")]`` gives it another
    credential's URL instead. Both URLs reach the database inside the
    platform. A deploy creates a declared database or credential the
    workspace lacks. An existing database keeps its size, disk, high
    availability and public address; `update` changes them.

    `size` names one of `get_database_options().sizes`. `disk` is the disk's size in whole
    gibibytes, such as ``"50Gi"``; unset, the server's default applies.

    ``high_availability=True`` adds a standby on a second machine in another
    availability zone that takes over when the primary fails and serves
    reads; the workload also receives `read_url_secret`, which `read_url` reads.
    ``public=True`` also gives each credential a URL on the internet, over
    TLS, for clients outside LazyCloud.
    """

    _engine: ClassVar[Literal["postgres", "valkey"]]

    name: str
    size: str = DEFAULT_DATABASE_SIZE
    high_availability: bool = field(default=False, kw_only=True)
    public: bool = field(default=False, kw_only=True)
    workspace: str | None = field(default=None, kw_only=True)

    def __post_init__(self) -> None:
        if not DISK_NAME_PATTERN.fullmatch(self.name):
            raise ValueError(
                "database name must be 1-63 lowercase letters, digits, or hyphens, "
                "starting and ending with a letter or digit"
            )
        if self.name.endswith("-ro"):
            raise ValueError("database name cannot end in -ro, which names a read address")
        if self.name.endswith("-public"):
            raise ValueError(
                "database name cannot end in -public, which names a public address's secret"
            )
        self._disk_gib()

    @property
    def url_secret(self) -> str:
        """The secret, and environment variable, that holds the connection URL."""
        return f"{self._secret_stem()}_URL"

    @property
    def password_secret(self) -> str:
        """The secret, and environment variable, that holds the password."""
        return f"{self._secret_stem()}_PASSWORD"

    @property
    def read_url_secret(self) -> str:
        """The secret that holds the read address's URL; it exists with high availability."""
        return f"{self._secret_stem()}_RO_URL"

    @property
    def url(self) -> str:
        """The connection URL, inside a workload that lists the database."""
        return _listed(self.url_secret, self.name)

    @property
    def password(self) -> str:
        """The password, inside a workload that lists the database."""
        return _listed(self.password_secret, self.name)

    @property
    def read_url(self) -> str:
        """The read address's URL, inside a workload that lists the database."""
        return _listed(self.read_url_secret, f"{self.name}, declared with high_availability=True,")

    @property
    def _secrets(self) -> tuple[str, ...]:
        """The secrets a workload that lists the database receives."""
        if self.high_availability:
            return self.url_secret, self.password_secret, self.read_url_secret
        return self.url_secret, self.password_secret

    def credential(
        self, name: str, access: Access | AccessName = "read_write"
    ) -> DatabaseCredential:
        """A credential of this database for ``databases=``; a deploy creates it when missing."""
        return DatabaseCredential(self, name, access)

    def create(self) -> DatabaseInfo:
        """Create the database, or return the one that already has this name."""
        client = databases_client(self.workspace)
        found = client.find_database(self.name)
        if found is None:
            return create_database(client, self._request())
        return _runs(found, self._engine)

    def restore(self, backup_id: str) -> DatabaseInfo:
        """Create this database from a backup; the name must be free.

        The disk is at least as large as the backup's data.
        """
        client = databases_client(self.workspace)
        backup = client.get_backup(backup_id)
        if backup.engine.value != self._engine:
            raise ConfigurationError(
                f"backup {backup.id} is a {backup.engine.value} backup, not {self._engine}"
            )
        return create_database(client, self._request(restore_from=backup.id))

    def info(self) -> DatabaseInfo:
        """The database as it is now: its status, size, disk and connection."""
        return self._found()[1]

    def wait(self, *, timeout: float | None = None) -> DatabaseInfo:
        """Wait until the database serves and return it.

        Raises `DatabaseNotReadyError` when it fails or stops instead, and
        `TimeoutError` when `timeout` seconds pass first. After an upgrade that
        went back it serves the version it had and `upgrade_failure` is set.
        """
        from lazycloud.terminal import Terminal

        client, found = self._found()
        return wait_ready(client, found, terminal=Terminal(quiet=True), timeout=timeout)

    def start(self) -> DatabaseInfo:
        """Run a stopped database again."""
        client, found = self._found()
        return client.start_database(found.id)

    def stop(self) -> DatabaseInfo:
        """Stop the engine and keep the database, its disk and its backups."""
        client, found = self._found()
        return client.stop_database(found.id)

    def update(
        self,
        *,
        size: str | None = None,
        disk: str | None = None,
        disk_limit: str | None = None,
        high_availability: bool | None = None,
        public: bool | None = None,
        major_version: int | None = None,
    ) -> DatabaseInfo:
        """Change what is given and keep the rest.

        Another `size` restarts the engine. `disk` grows the disk while the
        database runs; a disk never shrinks. ``disk_limit="200Gi"`` lets the disk
        grow by itself as it fills, never past that size, and ``""`` stops that.

        `major_version` upgrades the engine, on its own. The database stops, a
        backup is taken and its data is converted, then it starts; a cache starts
        empty. The addresses and passwords stay. After a failure
        `info().upgrade_failure` says why and what to do, and the database serves
        the version it had or, when the new version does not start, is stopped.
        """
        request = database_update_request(
            size=size,
            disk=disk,
            disk_limit=disk_limit,
            high_availability=high_availability,
            public=public,
            major_version=major_version,
        )
        client, found = self._found()
        return client.update_database(found.id, request)

    def delete(self, *, final_backup: bool) -> DatabaseDeletion:
        """Delete the database, its secrets and its disk.

        With `final_backup` a durable database is backed up first; without it
        its earlier backups go too.
        """
        client, found = self._found()
        return client.delete_database(found.id, final_backup=final_backup)

    def backup(self) -> DatabaseBackup:
        """Take a backup now; once ready it replaces the earlier one."""
        client, found = self._found()
        return client.create_backup(found.id)

    def backups(self) -> Iterator[DatabaseBackup]:
        """This database's backups, newest first."""
        from lazycloud.clients.api import pages

        client, found = self._found()
        for page in pages(lambda cursor: client.list_backups(database=found.id, cursor=cursor)):
            yield from page.backups

    def logs(
        self, *, tail: int | None = None, after: int = 0, follow: bool = False
    ) -> Iterator[LogEntry]:
        """What the engine wrote, oldest first.

        `tail` keeps only the last lines, `after` skips the lines up to an entry's
        id, and `follow` waits for more. A stream that drops is resumed.
        """
        from lazycloud.session.logs import read_logs

        client, found = self._found()
        yield from read_logs(
            lambda after, tail: client.stream_database_logs(
                found.id, after=after, tail=tail, follow=follow
            ),
            tail=tail,
            after=after,
        )

    def credentials(self) -> Iterator[DatabaseCredentialInfo]:
        """The database's credentials, the default first."""
        client, found = self._found()
        yield from client.all_credentials(found.id)

    def create_credential(
        self, name: str, access: Access | AccessName = "read_write"
    ) -> DatabaseCredentialInfo:
        """Add a user with a password of its own; its secrets exist on return."""
        request = credential_request(name, access)
        client, found = self._found()
        return client.create_credential(found.id, request)

    def rotate_credential(self, name: str | None = None) -> CredentialRotation:
        """Give a credential, the default one when unnamed, a new password.

        Open sessions stay; once the database takes the new password, the
        containers of workloads that receive its secrets restart with it.
        """
        client, found = self._found()
        return client.rotate_credential(found.id, name or "default")

    def delete_credential(self, name: str) -> None:
        """Delete a credential and end its sessions.

        Refused while a workload's active release receives its secrets.
        """
        client, found = self._found()
        client.delete_credential(found.id, name)

    def _declaration(self) -> DatabaseDeclaration:
        return DatabaseDeclaration(self._request())

    def _secret_stem(self) -> str:
        return _secret_stem(self.name)

    def _disk_gib(self) -> int | None:
        raise NotImplementedError

    def _mode(self) -> Literal["durable", "cache"]:
        return "durable"

    def _request(self, *, restore_from: str | None = None) -> api.CreateDatabaseRequest:
        return database_request(
            self.name,
            self.size,
            engine=self._engine,
            mode=self._mode(),
            disk_gib=self._disk_gib(),
            restore_from=restore_from,
            high_availability=self.high_availability,
            public=self.public,
        )

    def _found(self) -> tuple[DatabasesClient, api.Database]:
        client = databases_client(self.workspace)
        found = client.find_database(self.name)
        if found is None:
            raise DatabaseNotFoundError(self.name)
        return client, _runs(found, self._engine)


@dataclass(frozen=True, slots=True)
class DatabaseCredential:
    """A database credential a workload lists in ``databases=``.

    The workload receives `url_secret`, and `read_url_secret` when the
    database declares high availability, but not the default credential's
    secrets. `url` and `read_url` read them.
    """

    _database: _ManagedDatabase
    _name: str
    _access: Access | AccessName = "read_write"

    def __post_init__(self) -> None:
        credential_request(self._name, self._access)

    @property
    def url_secret(self) -> str:
        """The secret, and environment variable, that holds this credential's URL."""
        return f"{self._secret_stem()}_URL"

    @property
    def read_url_secret(self) -> str:
        """The secret that holds this credential's read URL; it exists with high availability."""
        return f"{self._secret_stem()}_RO_URL"

    @property
    def url(self) -> str:
        """This credential's URL, inside a workload that lists it."""
        return _listed(self.url_secret, self._listing())

    @property
    def read_url(self) -> str:
        """This credential's read URL, inside a workload that lists it."""
        return _listed(
            self.read_url_secret, f"{self._listing()}, declared with high_availability=True,"
        )

    @property
    def _secrets(self) -> tuple[str, ...]:
        """The secrets a workload that lists the credential receives."""
        if self._database.high_availability:
            return self.url_secret, self.read_url_secret
        return (self.url_secret,)

    def _declaration(self) -> DatabaseDeclaration:
        return DatabaseDeclaration(
            self._database._request(), (credential_request(self._name, self._access),)
        )

    def _secret_stem(self) -> str:
        return f"{self._database._secret_stem()}__{self._name.upper()}"

    def _listing(self) -> str:
        return f"{self._database.name}'s credential {self._name}"


def _secret_stem(database: str) -> str:
    return "LAZYCLOUD_DB_" + database.replace("-", "_").upper()


def _listed(secret: str, listing: str) -> str:
    value = os.environ.get(secret)
    if value is None:
        raise DatabaseNotListedError(secret, listing)
    return value


DatabaseUse: TypeAlias = _ManagedDatabase | DatabaseCredential


@dataclass(frozen=True, slots=True)
class DatabaseDeclaration:
    """A database a workload needs before it deploys, with the credentials it lists."""

    request: api.CreateDatabaseRequest
    credentials: tuple[api.CreateDatabaseCredentialRequest, ...] = ()


def credential_request(name: str, access: str) -> api.CreateDatabaseCredentialRequest:
    from lazycloud.contracts.api import CreateDatabaseCredentialRequest

    return valid_request(
        CreateDatabaseCredentialRequest.model_validate, {"name": name, "access": access}
    )


@dataclass(frozen=True, slots=True)
class Postgres(_ManagedDatabase):
    """A managed Postgres database with a durable disk.

    ```python
    from lazycloud import App, Image, Postgres

    app = App("notes")
    db = Postgres("notes", disk="20Gi")


    # Deploying creates the database if it is missing.
    @app.function(image=Image(python_packages=["psycopg[binary]"]), databases=[db])
    def count_notes() -> int:
        import psycopg

        with psycopg.connect(db.url) as connection:
            connection.execute("create table if not exists notes (body text)")
            return connection.execute("select count(*) from notes").fetchone()[0]
    ```
    """

    _engine: ClassVar[Literal["postgres", "valkey"]] = "postgres"

    disk: str | None = None

    def _disk_gib(self) -> int | None:
        return requested_disk_gib(self.disk)


@dataclass(frozen=True, slots=True)
class Valkey(_ManagedDatabase):
    """A managed Valkey database, which speaks the Redis protocol.

    Durable by default, on a disk. With ``cache=True`` it has no disk and
    starts empty after every restart.

    ```python
    from lazycloud import App, Image, Valkey

    app = App("hits")
    cache = Valkey("hits", cache=True)


    @app.function(image=Image(python_packages=["valkey"]), databases=[cache])
    def count_hit() -> int:
        import valkey

        return valkey.Valkey.from_url(cache.url).incr("hits")
    ```
    """

    _engine: ClassVar[Literal["postgres", "valkey"]] = "valkey"

    disk: str | None = None
    cache: bool = False

    def _disk_gib(self) -> int | None:
        return requested_disk_gib(self.disk, cache=self.cache)

    def _mode(self) -> Literal["durable", "cache"]:
        return "cache" if self.cache else "durable"


def ensure_databases(
    declared: Iterable[DatabaseDeclaration], *, client: DatabasesClient, terminal: Terminal
) -> None:
    databases: dict[
        str, tuple[api.CreateDatabaseRequest, list[api.CreateDatabaseCredentialRequest]]
    ] = {}
    for item in declared:
        _, credentials = databases.setdefault(item.request.model_dump_json(), (item.request, []))
        credentials += [each for each in item.credentials if each not in credentials]
    for request, credentials in databases.values():
        found = _ensure_database(request, client=client, terminal=terminal)
        if credentials:
            _ensure_credentials(found, credentials, client=client)


def _runs(found: api.Database, engine: str) -> api.Database:
    if found.engine.value != engine:
        raise ConfigurationError(f"database {found.name} runs {found.engine.value}, not {engine}")
    return found


def _ensure_database(
    request: api.CreateDatabaseRequest, *, client: DatabasesClient, terminal: Terminal
) -> api.Database:
    name = request.name
    found = client.find_database(name)
    if found is not None:
        if request.engine is not None:
            _runs(found, request.engine.value)
        if request.high_availability and not found.high_availability:
            raise ConfigurationError(
                f"database {name} has no high availability, so the secret "
                f"{_secret_stem(name)}_RO_URL does not exist; `lazycloud database update "
                f"{name} --high-availability` turns it on"
            )
        return found
    with terminal.step("Database", name) as step:
        created = create_database(client, request)
        step.done(f"{created.name} · {created.engine.value} {created.size}")
    return created


def _ensure_credentials(
    database: api.Database,
    credentials: Iterable[api.CreateDatabaseCredentialRequest],
    *,
    client: DatabasesClient,
) -> None:
    existing = {credential.name: credential for credential in client.all_credentials(database.id)}
    for credential in credentials:
        found = existing.get(credential.name)
        if found is None:
            client.create_credential(database.id, credential)
        elif found.access is not credential.access:
            raise ConfigurationError(
                f"credential {credential.name} of database {database.name} has "
                f"{found.access.value} access, not {credential.access.value}; delete it to create "
                "it again with other access"
            )


def create_database(client: DatabasesClient, request: api.CreateDatabaseRequest) -> api.Database:
    """Create a database unless the workspace's options say it cannot have one."""
    options = client.get_options()
    if not options.available:
        raise DatabaseUnavailableError(options)
    return client.create_database(request)


def wait_ready(
    client: DatabasesClient,
    database: api.Database,
    *,
    terminal: Terminal,
    timeout: float | None = None,
) -> api.Database:
    """Poll until the database serves; a failed or stopped one raises with its status."""
    from lazycloud.contracts.api import DatabasePhase
    from lazycloud.session.task import TRANSIENT_BUDGET_SECONDS, retry_transient

    database_id = database.id
    deadline = None if timeout is None else time.monotonic() + timeout
    with terminal.step("Database", database.name) as step:
        while database.status.phase is not DatabasePhase.ready:
            phase = database.status.phase
            if phase is DatabasePhase.failed:
                raise DatabaseNotReadyError(database, "failed")
            if phase in (DatabasePhase.stopping, DatabasePhase.stopped):
                raise DatabaseNotReadyError(database, "is stopped")
            if deadline is not None and time.monotonic() >= deadline:
                raise TimeoutError(
                    f"database {database.name} is still {status_text(database)} "
                    f"after {timeout:g} seconds"
                )
            step.update(f"{database.name} · {status_text(database)}")
            time.sleep(
                READY_POLL_SECONDS
                if deadline is None
                else min(READY_POLL_SECONDS, max(0.0, deadline - time.monotonic()))
            )
            database = retry_transient(
                lambda: client.get_database(database_id),
                seconds=TRANSIENT_BUDGET_SECONDS
                if deadline is None
                else min(TRANSIENT_BUDGET_SECONDS, deadline - time.monotonic()),
            )
        step.done(f"{database.name} · ready")
    return database


def databases(*, workspace: str | None = None) -> Iterator[DatabaseInfo]:
    """Every database in the workspace, by name."""
    from lazycloud.clients.api import pages

    client = databases_client(workspace)
    for page in pages(lambda cursor: client.list_databases(cursor=cursor)):
        yield from page.databases


def get_database_options(*, workspace: str | None = None) -> DatabaseOptions:
    """Whether the workspace can have databases, and the sizes, engines and disk range."""
    return databases_client(workspace).get_options()


def delete_database_backup(id: str, *, workspace: str | None = None) -> None:
    """Delete a backup; refused while a database is being restored from it."""
    databases_client(workspace).delete_backup(id)


def declared_databases(databases: Iterable[DatabaseUse]) -> list[DatabaseDeclaration]:
    return [use._declaration() for use in databases]


def workload_secrets(secrets: Iterable[str] | None, databases: Iterable[DatabaseUse]) -> list[str]:
    names = [str(secret) for secret in secrets or ()]
    names += [secret for use in databases for secret in use._secrets]
    return list(dict.fromkeys(names))


__all__ = [
    "DEFAULT_DATABASE_SIZE",
    "DatabaseCredential",
    "DatabaseDeclaration",
    "DatabaseUse",
    "Postgres",
    "Valkey",
    "create_database",
    "credential_request",
    "database_disk_gib",
    "database_request",
    "database_update_request",
    "databases",
    "declared_databases",
    "delete_database_backup",
    "ensure_databases",
    "get_database_options",
    "requested_disk_gib",
    "status_text",
    "wait_ready",
    "workload_secrets",
]
