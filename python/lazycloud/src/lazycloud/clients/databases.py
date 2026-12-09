from __future__ import annotations

from collections.abc import Iterator
from dataclasses import dataclass
from uuid import UUID

from lazycloud.clients.api import ApiClient, _query, pages, workspace_path
from lazycloud.contracts.api import (
    ContainerLogEntry,
    CreateDatabaseCredentialRequest,
    CreateDatabaseRequest,
    Database,
    DatabaseBackup,
    DatabaseBackupPage,
    DatabaseCredential,
    DatabaseCredentialPage,
    DatabaseCredentialRotation,
    DatabaseDeletion,
    DatabaseOptions,
    DatabasePage,
    UpdateDatabaseRequest,
)


@dataclass
class DatabasesClient:
    api: ApiClient
    workspace: str

    def get_options(self) -> DatabaseOptions:
        return self.api._send(
            DatabaseOptions, "GET", workspace_path(self.workspace, "databases", "options")
        )

    def list_databases(self, *, name: str | None = None, cursor: str | None = None) -> DatabasePage:
        return self.api._send(
            DatabasePage,
            "GET",
            workspace_path(self.workspace, "databases"),
            params=_query(name=name, cursor=cursor),
        )

    def find_database(self, name: str) -> Database | None:
        found = self.list_databases(name=name).databases
        return found[0] if found else None

    def get_database(self, database: UUID) -> Database:
        return self.api._send(Database, "GET", self._database(database))

    def create_database(self, request: CreateDatabaseRequest) -> Database:
        return self.api._send(
            Database, "POST", workspace_path(self.workspace, "databases"), body=request
        )

    def update_database(self, database: UUID, request: UpdateDatabaseRequest) -> Database:
        return self.api._send(Database, "PATCH", self._database(database), body=request)

    def delete_database(self, database: UUID, *, final_backup: bool = True) -> DatabaseDeletion:
        return self.api._send(
            DatabaseDeletion,
            "DELETE",
            self._database(database),
            params=None if final_backup else {"final_backup": "false"},
        )

    def start_database(self, database: UUID) -> Database:
        return self.api._send(Database, "POST", self._database(database, "start"))

    def stop_database(self, database: UUID) -> Database:
        return self.api._send(Database, "POST", self._database(database, "stop"))

    def stream_database_logs(
        self, database: UUID, *, after: int = 0, tail: int | None = None, follow: bool = False
    ) -> Iterator[ContainerLogEntry]:
        return self.api._stream_lines(
            ContainerLogEntry,
            self._database(database, "logs"),
            after=after,
            tail=tail,
            follow=follow,
        )

    def list_credentials(
        self, database: UUID, *, cursor: str | None = None
    ) -> DatabaseCredentialPage:
        return self.api._send(
            DatabaseCredentialPage,
            "GET",
            self._database(database, "credentials"),
            params=_query(cursor=cursor),
        )

    def all_credentials(self, database: UUID) -> list[DatabaseCredential]:
        return [
            credential
            for page in pages(lambda cursor: self.list_credentials(database, cursor=cursor))
            for credential in page.credentials
        ]

    def get_credential(self, database: UUID, credential: str) -> DatabaseCredential:
        return self.api._send(
            DatabaseCredential, "GET", self._database(database, "credentials", credential)
        )

    def create_credential(
        self, database: UUID, request: CreateDatabaseCredentialRequest
    ) -> DatabaseCredential:
        return self.api._send(
            DatabaseCredential, "POST", self._database(database, "credentials"), body=request
        )

    def delete_credential(self, database: UUID, credential: str) -> None:
        self.api._send(None, "DELETE", self._database(database, "credentials", credential))

    def rotate_credential(self, database: UUID, credential: str) -> DatabaseCredentialRotation:
        return self.api._send(
            DatabaseCredentialRotation,
            "POST",
            self._database(database, "credentials", credential, "rotate"),
        )

    def create_backup(self, database: UUID) -> DatabaseBackup:
        return self.api._send(DatabaseBackup, "POST", self._database(database, "backups"))

    def list_backups(
        self, *, database: UUID | None = None, cursor: str | None = None
    ) -> DatabaseBackupPage:
        return self.api._send(
            DatabaseBackupPage,
            "GET",
            workspace_path(self.workspace, "database-backups"),
            params=_query(
                database_id=str(database) if database is not None else None, cursor=cursor
            ),
        )

    def get_backup(self, backup: UUID) -> DatabaseBackup:
        return self.api._send(
            DatabaseBackup, "GET", workspace_path(self.workspace, "database-backups", str(backup))
        )

    def delete_backup(self, backup: UUID) -> None:
        self.api._send(
            None, "DELETE", workspace_path(self.workspace, "database-backups", str(backup))
        )

    def _database(self, database: UUID, *segments: str) -> str:
        return workspace_path(self.workspace, "databases", str(database), *segments)


__all__ = ["DatabasesClient"]
