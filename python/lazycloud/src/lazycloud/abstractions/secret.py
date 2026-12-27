from __future__ import annotations

from dataclasses import dataclass
from datetime import datetime
from typing import TYPE_CHECKING

from pydantic import Field

from lazycloud._shared.timestamps import utc_now
from lazycloud.clients.api import ApiClient
from lazycloud.contracts import ContractModel
from lazycloud.control import (
    ControlClientConfig,
    ResourceControlBinding,
    api_client,
    require_workspace,
)
from lazycloud.exceptions import SdkError

if TYPE_CHECKING:
    from lazycloud.contracts import api


class SecretOperationError(RuntimeError):
    pass


class SecretRecord(ContractModel):
    name: str
    value: str = Field(repr=False)
    created_at: datetime = Field(default_factory=utc_now)
    updated_at: datetime = Field(default_factory=utc_now)

    def masked(self) -> str:
        if not self.value:
            return ""
        return "*" * 8


@dataclass(slots=True)
class Secret(ResourceControlBinding[ApiClient]):
    """A workspace secret. Workloads that list it in `secrets=` receive its
    value as an environment variable of the same name."""

    name: str
    workspace: str | None = None

    def _connect(self, config: ControlClientConfig) -> ApiClient:
        return api_client(config)

    def _session(self) -> tuple[ApiClient, str]:
        return self.control_client, require_workspace(self._config())

    def create(self, value: str) -> SecretRecord:
        """Create the secret; an existing one is an error."""
        client, workspace = self._session()
        try:
            client.set_secret(workspace, self.name, value, exists=False)
        except SdkError as exc:
            raise SecretOperationError(
                _message(exc, f"failed to create secret: {self.name}")
            ) from exc
        return self.record()

    def update(self, value: str) -> SecretRecord:
        """Replace an existing secret's value."""
        client, workspace = self._session()
        try:
            client.set_secret(workspace, self.name, value, exists=True)
        except SdkError as exc:
            raise SecretOperationError(
                _message(exc, f"failed to update secret: {self.name}")
            ) from exc
        return self.record()

    def set(self, value: str) -> SecretRecord:
        """Create the secret or replace its value."""
        client, workspace = self._session()
        try:
            client.set_secret(workspace, self.name, value)
        except SdkError as exc:
            raise SecretOperationError(_message(exc, f"failed to set secret: {self.name}")) from exc
        return self.record()

    def get(self) -> str:
        return self.record().value

    def info(self) -> api.Secret:
        """When the secret was written and which workloads use it, without its value."""
        client, workspace = self._session()
        try:
            return client.get_secret(workspace, self.name)
        except SdkError as exc:
            raise SecretOperationError(_message(exc, f"secret not found: {self.name}")) from exc

    def record(self) -> SecretRecord:
        client, workspace = self._session()
        try:
            secret = client.get_secret_value(workspace, self.name)
        except SdkError as exc:
            raise SecretOperationError(_message(exc, f"secret not found: {self.name}")) from exc
        return SecretRecord.model_validate(secret.model_dump())

    def delete(self) -> bool:
        client, workspace = self._session()
        try:
            client.delete_secret(workspace, self.name)
        except SdkError as exc:
            raise SecretOperationError(
                _message(exc, f"failed to delete secret: {self.name}")
            ) from exc
        return True


def _message(exc: SdkError, fallback: str) -> str:
    message = getattr(exc, "message", "") or str(exc)
    return message or fallback


__all__ = [
    "Secret",
    "SecretOperationError",
    "SecretRecord",
]
