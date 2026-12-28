from __future__ import annotations

from dataclasses import dataclass, field
from typing import TYPE_CHECKING

from lazycloud.control import WorkspaceObject

if TYPE_CHECKING:
    from lazycloud.clients.api import ApiClient
    from lazycloud.results import SecretInfo


@dataclass(slots=True)
class Secret(WorkspaceObject[tuple["ApiClient", str]]):
    """A workspace secret. Workloads that list it in `secrets=` receive its
    value as an environment variable of the same name.

    ```python
    import os

    from lazycloud import App, Secret

    app = App("mail")
    api_key = Secret("MAIL_API_KEY")


    @app.function(secrets=[api_key.name])
    def has_key() -> bool:
        return bool(os.environ[api_key.name])


    if __name__ == "__main__":
        api_key.set(os.environ[api_key.name])
    ```
    """

    name: str
    workspace: str | None = field(default=None, kw_only=True)

    def _connect(self, client: ApiClient, workspace: str) -> tuple[ApiClient, str]:
        return client, workspace

    def create(self, value: str) -> None:
        """Create the secret; an existing one is an error."""
        client, workspace = self._client
        client.set_secret(workspace, self.name, value, exists=False)

    def update(self, value: str) -> None:
        """Replace an existing secret's value."""
        client, workspace = self._client
        client.set_secret(workspace, self.name, value, exists=True)

    def set(self, value: str) -> None:
        """Create the secret or replace its value."""
        client, workspace = self._client
        client.set_secret(workspace, self.name, value)

    def get(self) -> str:
        """The secret's value."""
        client, workspace = self._client
        return client.get_secret_value(workspace, self.name).value

    def info(self) -> SecretInfo:
        """When the secret was written and which workloads use it, without its value."""
        client, workspace = self._client
        return client.get_secret(workspace, self.name)

    def delete(self) -> None:
        client, workspace = self._client
        client.delete_secret(workspace, self.name)


__all__ = ["Secret"]
