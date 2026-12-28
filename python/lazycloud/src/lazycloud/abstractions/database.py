from __future__ import annotations

import builtins
import os
import time
from collections.abc import Iterable, Iterator
from contextlib import contextmanager
from dataclasses import dataclass, field
from typing import TYPE_CHECKING, ClassVar, Literal, TypeAlias
from uuid import UUID

from lazycloud._shared.disks import DISK_NAME_PATTERN
from lazycloud._shared.resources import parse_memory_mib
from lazycloud.control import databases_client, resolve_control_client_config
from lazycloud.exceptions import SdkError

if TYPE_CHECKING:
    from lazycloud.clients.databases import DatabasesClient
    from lazycloud.contracts import api
    from lazycloud.terminal import Terminal

DEFAULT_DATABASE_SIZE = "small"
READY_POLL_SECONDS = 2.0

_GIB = 1024**3

CredentialAccess = Literal["admin", "read_write", "read_only"]


class DatabaseOperationError(SdkError):
    pass


class DatabaseNotFoundError(DatabaseOperationError):
    def __init__(self, name: str) -> None:
        self.name = name
        super().__init__(f"database not found: {name}")


class DatabaseUnavailableError(DatabaseOperationError):
    """The workspace cannot have databases; `reason` is the server's code for why."""

    def __init__(self, options: api.DatabaseOptions) -> None:
        self.reason = options.unavailable_reason
        super().__init__(options.unavailable_message or "this workspace cannot create databases")


class DatabaseNotListedError(DatabaseOperationError):
    def __init__(self, secret: str, listing: str) -> None:
        self.secret = secret
        super().__init__(f"{secret} is not set: list {listing} in this workload's databases=")


class DatabaseNotReadyError(DatabaseOperationError):
    """The database failed, stopped, or was still starting when the wait ended."""

    def __init__(self, database: api.Database, problem: str) -> None:
        self.database = database
        status = database.status
        detail = status.message or (status.reason.value if status.reason else "")
        super().__init__(f"database {database.name} {problem}" + (f": {detail}" if detail else ""))


def database_disk_gib(value: str | int) -> int:
    """A disk size such as ``"20Gi"``, or a number of bytes, as whole gibibytes."""
    if isinstance(value, int):
        size = value
    else:
        try:
            mib = parse_memory_mib(value)
        except ValueError:
            mib = None
        if mib is None:
            raise ValueError(f"database disk size is not a size such as 20Gi: {value!r}")
        size = mib * 1024**2
    if size < _GIB or size % _GIB:
        raise ValueError(f"database disk size must be whole gibibytes, not {value!r}")
    return size // _GIB


def database_volume_gib(disk: str | int | None, *, cache: bool = False) -> int | None:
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
    volume_gib: int | None = None,
    restore_from: UUID | None = None,
    high_availability: bool = False,
    public: bool = False,
) -> api.CreateDatabaseRequest:
    """The request that creates a database; one restored from a backup takes its engine."""
    from lazycloud.contracts.api import (
        CreateDatabaseRequest,
        DatabaseEngine,
        DatabaseMode,
    )

    request = CreateDatabaseRequest(name=name, size=size)
    if volume_gib is not None:
        request.volume_gib = volume_gib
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
    high_availability: bool | None = None,
    public: bool | None = None,
    auto_grow: bool | None = None,
    disk_limit: str | int | None = None,
) -> api.UpdateDatabaseRequest:
    """The request that changes high availability, the public address or disk auto growth.

    A `disk_limit` turns auto growth on up to that size, and ``auto_grow=False`` turns it off.
    """
    from lazycloud.contracts.api import UpdateDatabaseRequest

    if high_availability is None and public is None and auto_grow is None and disk_limit is None:
        raise ValueError(
            "a database update names high_availability, public, auto_grow or disk_limit"
        )
    if auto_grow is False and disk_limit is not None:
        raise ValueError("a disk_limit turns auto growth on; pass it or auto_grow=False, not both")
    if auto_grow and disk_limit is None:
        raise ValueError("auto growth needs a disk_limit, the size the disk never grows past")
    request = UpdateDatabaseRequest()
    if high_availability is not None:
        request.high_availability = high_availability
    if public is not None:
        request.public = public
    if disk_limit is not None:
        request.volume_auto_grow = True
        request.volume_auto_grow_limit_gib = database_disk_gib(disk_limit)
    elif auto_grow is not None:
        request.volume_auto_grow = False
    return request


def status_text(database: api.Database) -> str:
    """The phase, with the reason the server gave for it when there is one."""
    status = database.status
    if status.reason is None:
        return status.phase.value
    return f"{status.phase.value} ({status.reason.value.replace('_', ' ')})"


@dataclass(frozen=True, slots=True)
class ManagedDatabase:
    """A managed database, named in the workspace.

    A workload that lists it in ``databases=`` receives the default
    credential's secrets `url_secret` and `password_secret` as environment
    variables, which `url` and `password` read;
    ``databases=[db.credential("reporting")]`` gives it another
    credential's URL instead. Both URLs reach the database inside the
    platform. A deploy creates a declared database or credential the
    workspace lacks. An existing database keeps its size, disk, high
    availability and public address; `resize`, `grow` and `update` change them.

    `size` names one of `options().sizes`. `disk` is the disk's size in whole
    gibibytes, such as ``"50Gi"``; unset, the server's default applies.

    ``high_availability=True`` adds a standby on a second machine in another
    availability zone that takes over when the primary fails and serves
    reads; the workload also receives `read_url_secret`, which `read_url` reads.
    ``public=True`` also gives each credential a URL on the internet, over
    TLS, for clients outside LazyCloud.
    """

    engine: ClassVar[Literal["postgres", "valkey"]]

    name: str
    size: str = DEFAULT_DATABASE_SIZE
    high_availability: bool = field(default=False, kw_only=True)
    public: bool = field(default=False, kw_only=True)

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
    def secrets(self) -> tuple[str, ...]:
        """The secrets a workload that lists the database receives."""
        if self.high_availability:
            return self.url_secret, self.password_secret, self.read_url_secret
        return self.url_secret, self.password_secret

    def credential(self, name: str, access: CredentialAccess = "read_write") -> DatabaseCredential:
        """A credential of this database for ``databases=``; a deploy creates it when missing."""
        return DatabaseCredential(self, name, access)

    @classmethod
    def list(cls, *, workspace: str | None = None) -> builtins.list[api.Database]:
        """Every database of this engine in the workspace, by name."""
        from lazycloud.clients.api import pages

        with _operation("list databases"):
            client = _client(workspace)
            return [
                database
                for page in pages(lambda cursor: client.list_databases(cursor=cursor))
                for database in page.databases
                if database.engine.value == cls.engine
            ]

    @staticmethod
    def options(*, workspace: str | None = None) -> api.DatabaseOptions:
        """Whether the workspace can have databases, and the sizes, engines and disk range."""
        with _operation("read database options"):
            return _client(workspace).get_options()

    def create(self, *, workspace: str | None = None) -> api.Database:
        """Create the database, or return the one that already has this name."""
        with _operation(f"create database {self.name}"):
            client = _client(workspace)
            found = client.find_database(self.name)
            if found is None:
                return create_database(client, self._request())
            return self._checked(found)

    def restore(
        self, backup: UUID | str | api.DatabaseBackup, *, workspace: str | None = None
    ) -> api.Database:
        """Create this database from a backup; the name must be free.

        The disk is at least as large as the backup's data.
        """
        from lazycloud.contracts.api import DatabaseBackup

        with _operation(f"restore database {self.name}"):
            client = _client(workspace)
            source = (
                backup
                if isinstance(backup, DatabaseBackup)
                else client.get_backup(UUID(str(backup)))
            )
            if source.engine.value != self.engine:
                raise DatabaseOperationError(
                    f"backup {source.id} is a {source.engine.value} backup, not {self.engine}"
                )
            return create_database(client, self._request(restore_from=source.id))

    def get(self, *, workspace: str | None = None) -> api.Database:
        """The database as it is now: its status, size, disk and connection."""
        with _operation(f"get database {self.name}"):
            return self._found(_client(workspace))

    def wait(
        self, *, timeout_seconds: float | None = None, workspace: str | None = None
    ) -> api.Database:
        """Wait until the database serves and return it.

        Raises `DatabaseNotReadyError` when it fails or stops instead, or when
        `timeout_seconds` pass first; the error carries the last status.
        """
        from lazycloud.terminal import Terminal

        with _operation(f"wait for database {self.name}"):
            client = _client(workspace)
            return wait_ready(
                client,
                self._found(client),
                terminal=Terminal(quiet=True),
                timeout_seconds=timeout_seconds,
            )

    def start(self, *, workspace: str | None = None) -> api.Database:
        """Run a stopped database again."""
        with _operation(f"start database {self.name}"):
            client = _client(workspace)
            return client.start_database(self._found(client).id)

    def stop(self, *, workspace: str | None = None) -> api.Database:
        """Stop the engine and keep the database, its disk and its backups."""
        with _operation(f"stop database {self.name}"):
            client = _client(workspace)
            return client.stop_database(self._found(client).id)

    def resize(self, size: str, *, workspace: str | None = None) -> api.Database:
        """Move the database to another size, which restarts its engine."""
        from lazycloud.contracts.api import UpdateDatabaseRequest

        with _operation(f"resize database {self.name}"):
            client = _client(workspace)
            return client.update_database(self._found(client).id, UpdateDatabaseRequest(size=size))

    def grow(self, disk: str | int, *, workspace: str | None = None) -> api.Database:
        """Grow the disk while the database runs; a disk never shrinks."""
        from lazycloud.contracts.api import UpdateDatabaseRequest

        volume_gib = database_disk_gib(disk)
        with _operation(f"grow database {self.name}"):
            client = _client(workspace)
            return client.update_database(
                self._found(client).id, UpdateDatabaseRequest(volume_gib=volume_gib)
            )

    def update(
        self,
        *,
        high_availability: bool | None = None,
        public: bool | None = None,
        auto_grow: bool | None = None,
        disk_limit: str | int | None = None,
        workspace: str | None = None,
    ) -> api.Database:
        """Change high availability, the public address or disk auto growth.

        ``disk_limit="200Gi"`` lets the disk grow by itself as it fills, never
        past that size, and ``auto_grow=False`` stops that.
        """
        request = database_update_request(
            high_availability=high_availability,
            public=public,
            auto_grow=auto_grow,
            disk_limit=disk_limit,
        )
        with _operation(f"update database {self.name}"):
            client = _client(workspace)
            return client.update_database(self._found(client).id, request)

    def delete(
        self, *, final_backup: bool = True, workspace: str | None = None
    ) -> api.DatabaseDeletion:
        """Delete the database, its secrets and its disk.

        A durable database is backed up first unless `final_backup` is false,
        in which case its earlier backups go too.
        """
        with _operation(f"delete database {self.name}"):
            client = _client(workspace)
            return client.delete_database(self._found(client).id, final_backup=final_backup)

    def backup(self, *, workspace: str | None = None) -> api.DatabaseBackup:
        """Take a backup now; once ready it replaces the earlier one."""
        with _operation(f"back up database {self.name}"):
            client = _client(workspace)
            return client.create_backup(self._found(client).id)

    def backups(self, *, workspace: str | None = None) -> builtins.list[api.DatabaseBackup]:
        """This database's backups, newest first."""
        from lazycloud.clients.api import pages

        with _operation(f"list backups of database {self.name}"):
            client = _client(workspace)
            database = self._found(client).id
            return [
                backup
                for page in pages(
                    lambda cursor: client.list_backups(database=database, cursor=cursor)
                )
                for backup in page.backups
            ]

    @staticmethod
    def delete_backup(backup: UUID | str, *, workspace: str | None = None) -> None:
        """Delete a backup; refused while a database is being restored from it."""
        with _operation(f"delete backup {backup}"):
            _client(workspace).delete_backup(UUID(str(backup)))

    def logs(
        self,
        *,
        tail: int | None = None,
        follow: bool = False,
        after: int = 0,
        workspace: str | None = None,
    ) -> Iterator[api.ContainerLogEntry]:
        """What the engine wrote, oldest first.

        `tail` keeps only the last lines, and `follow` keeps the stream open
        and resumes one that drops.
        """
        with _operation(f"read logs of database {self.name}"):
            client = _client(workspace)
            database = self._found(client).id
            if not follow:
                yield from client.stream_database_logs(database, after=after, tail=tail)
                return
            from lazycloud.session.task import follow_log_stream

            yield from follow_log_stream(
                lambda cursor: client.stream_database_logs(
                    database,
                    after=cursor,
                    tail=tail if cursor == after else None,
                    follow=True,
                ),
                after=after,
            )

    def credentials(self, *, workspace: str | None = None) -> builtins.list[api.DatabaseCredential]:
        """The database's credentials, the default first."""
        with _operation(f"list credentials of database {self.name}"):
            client = _client(workspace)
            return client.all_credentials(self._found(client).id)

    def create_credential(
        self,
        name: str,
        access: CredentialAccess = "read_write",
        *,
        workspace: str | None = None,
    ) -> api.DatabaseCredential:
        """Add a user with a password of its own; its secrets exist on return."""
        request = credential_request(name, access)
        with _operation(f"create credential {name} of database {self.name}"):
            client = _client(workspace)
            return client.create_credential(self._found(client).id, request)

    def rotate_credential(
        self, name: str | None = None, *, workspace: str | None = None
    ) -> api.DatabaseCredentialRotation:
        """Give a credential, the default one when unnamed, a new password.

        Open sessions stay; once the database takes the new password, the
        containers of workloads that receive its secrets restart with it.
        """
        credential = name or "default"
        with _operation(f"rotate credential {credential} of database {self.name}"):
            client = _client(workspace)
            return client.rotate_credential(self._found(client).id, credential)

    def delete_credential(self, name: str, *, workspace: str | None = None) -> None:
        """Remove a credential and end its sessions.

        Refused while a workload's active release receives its secrets.
        """
        with _operation(f"delete credential {name} of database {self.name}"):
            client = _client(workspace)
            client.delete_credential(self._found(client).id, name)

    def declaration(self) -> DatabaseDeclaration:
        """What a workload that lists this database declares."""
        return DatabaseDeclaration(self._request())

    def _secret_stem(self) -> str:
        return _secret_stem(self.name)

    def _disk_gib(self) -> int | None:
        raise NotImplementedError

    def _mode(self) -> Literal["durable", "cache"]:
        return "durable"

    def _request(self, *, restore_from: UUID | None = None) -> api.CreateDatabaseRequest:
        return database_request(
            self.name,
            self.size,
            engine=self.engine,
            mode=self._mode(),
            volume_gib=self._disk_gib(),
            restore_from=restore_from,
            high_availability=self.high_availability,
            public=self.public,
        )

    def _found(self, client: DatabasesClient) -> api.Database:
        found = client.find_database(self.name)
        if found is None:
            raise DatabaseNotFoundError(self.name)
        return self._checked(found)

    def _checked(self, found: api.Database) -> api.Database:
        return _runs(found, self.engine)


@dataclass(frozen=True, slots=True)
class DatabaseCredential:
    """A database credential a workload lists in ``databases=``.

    The workload receives `url_secret`, and `read_url_secret` when the
    database declares high availability, but not the default credential's
    secrets. `url` and `read_url` read them.
    """

    database: ManagedDatabase
    name: str
    access: CredentialAccess = "read_write"

    def __post_init__(self) -> None:
        credential_request(self.name, self.access)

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
    def secrets(self) -> tuple[str, ...]:
        """The secrets a workload that lists the credential receives."""
        if self.database.high_availability:
            return self.url_secret, self.read_url_secret
        return (self.url_secret,)

    def declaration(self) -> DatabaseDeclaration:
        """What a workload that lists this credential declares."""
        return DatabaseDeclaration(
            self.database._request(), (credential_request(self.name, self.access),)
        )

    def _secret_stem(self) -> str:
        return f"{self.database._secret_stem()}__{self.name.upper()}"

    def _listing(self) -> str:
        return f"{self.database.name}'s credential {self.name}"


def _secret_stem(database: str) -> str:
    return "LAZYCLOUD_DB_" + database.replace("-", "_").upper()


def _listed(secret: str, listing: str) -> str:
    value = os.environ.get(secret)
    if value is None:
        raise DatabaseNotListedError(secret, listing)
    return value


DatabaseUse: TypeAlias = ManagedDatabase | DatabaseCredential


@dataclass(frozen=True, slots=True)
class DatabaseDeclaration:
    """A database a workload needs before it deploys, with the credentials it lists."""

    request: api.CreateDatabaseRequest
    credentials: tuple[api.CreateDatabaseCredentialRequest, ...] = ()


def credential_request(name: str, access: str) -> api.CreateDatabaseCredentialRequest:
    from lazycloud.contracts.api import CreateDatabaseCredentialRequest

    return CreateDatabaseCredentialRequest.model_validate({"name": name, "access": access})


@dataclass(frozen=True, slots=True)
class Postgres(ManagedDatabase):
    """A managed Postgres database with a durable disk."""

    engine: ClassVar[Literal["postgres", "valkey"]] = "postgres"

    disk: str | int | None = None

    def _disk_gib(self) -> int | None:
        return database_volume_gib(self.disk)


@dataclass(frozen=True, slots=True)
class Valkey(ManagedDatabase):
    """A managed Valkey database, which speaks the Redis protocol.

    Durable by default, on a disk. With ``cache=True`` it has no disk and
    starts empty after every restart.
    """

    engine: ClassVar[Literal["postgres", "valkey"]] = "valkey"

    disk: str | int | None = None
    cache: bool = False

    def _disk_gib(self) -> int | None:
        return database_volume_gib(self.disk, cache=self.cache)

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
        raise DatabaseOperationError(
            f"database {found.name} runs {found.engine.value}, not {engine}"
        )
    return found


def _ensure_database(
    request: api.CreateDatabaseRequest, *, client: DatabasesClient, terminal: Terminal
) -> api.Database:
    name = request.name
    with _operation(f"look up database {name}"):
        found = client.find_database(name)
    if found is not None:
        if request.engine is not None:
            _runs(found, request.engine.value)
        if request.high_availability and not found.high_availability:
            raise DatabaseOperationError(
                f"database {name} has no high availability, so the secret "
                f"{_secret_stem(name)}_RO_URL does not exist; `lazycloud database update "
                f"{name} --high-availability` turns it on"
            )
        return found
    with terminal.step("Database", name) as step, _operation(f"create database {name}"):
        created = create_database(client, request)
        step.done(f"{created.name} · {created.engine.value} {created.size}")
    return created


def _ensure_credentials(
    database: api.Database,
    credentials: Iterable[api.CreateDatabaseCredentialRequest],
    *,
    client: DatabasesClient,
) -> None:
    with _operation(f"list credentials of database {database.name}"):
        existing = {
            credential.name: credential for credential in client.all_credentials(database.id)
        }
    for credential in credentials:
        found = existing.get(credential.name)
        if found is None:
            with _operation(f"create credential {credential.name} of database {database.name}"):
                client.create_credential(database.id, credential)
        elif found.access is not credential.access:
            raise DatabaseOperationError(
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
    timeout_seconds: float | None = None,
) -> api.Database:
    """Poll until the database serves; a failed or stopped one raises with its status."""
    from lazycloud.contracts.api import DatabasePhase
    from lazycloud.session.task import TRANSIENT_BUDGET_SECONDS, retry_transient

    database_id = database.id
    deadline = None if timeout_seconds is None else time.monotonic() + timeout_seconds
    with terminal.step("Database", database.name) as step:
        while database.status.phase is not DatabasePhase.ready:
            phase = database.status.phase
            if phase is DatabasePhase.failed:
                raise DatabaseNotReadyError(database, "failed")
            if phase in (DatabasePhase.stopping, DatabasePhase.stopped):
                raise DatabaseNotReadyError(database, "is stopped")
            if deadline is not None and time.monotonic() >= deadline:
                raise DatabaseNotReadyError(database, f"is still {phase.value}")
            step.update(f"{database.name} · {status_text(database)}")
            time.sleep(READY_POLL_SECONDS)
            database = retry_transient(
                lambda: client.get_database(database_id),
                seconds=TRANSIENT_BUDGET_SECONDS
                if deadline is None
                else min(TRANSIENT_BUDGET_SECONDS, deadline - time.monotonic()),
            )
        step.done(f"{database.name} · ready")
    return database


def workload_secrets(
    secrets: Iterable[str] | None, databases: Iterable[DatabaseUse]
) -> builtins.list[str]:
    names = [str(secret) for secret in secrets or ()]
    names += [secret for use in databases for secret in use.secrets]
    return builtins.list(dict.fromkeys(names))


@contextmanager
def _operation(action: str) -> Iterator[None]:
    from lazycloud.clients.api import ApiConnectionError, ApiError

    try:
        yield
    except (ApiError, ApiConnectionError) as exc:
        raise DatabaseOperationError(f"failed to {action}: {exc}") from exc


def _client(workspace: str | None) -> DatabasesClient:
    return databases_client(resolve_control_client_config(workspace=workspace))


__all__ = [
    "DEFAULT_DATABASE_SIZE",
    "CredentialAccess",
    "DatabaseCredential",
    "DatabaseDeclaration",
    "DatabaseNotFoundError",
    "DatabaseNotReadyError",
    "DatabaseOperationError",
    "DatabaseUnavailableError",
    "DatabaseUse",
    "ManagedDatabase",
    "Postgres",
    "Valkey",
    "create_database",
    "credential_request",
    "database_disk_gib",
    "database_request",
    "database_update_request",
    "database_volume_gib",
    "ensure_databases",
    "status_text",
    "wait_ready",
    "workload_secrets",
]
