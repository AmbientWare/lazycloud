from __future__ import annotations

from typing import Annotated

import typer

from lazycloud._shared.serialization import to_json_value
from lazycloud._terminal.cards import notice_card, result_card
from lazycloud._terminal.formatting import timestamp
from lazycloud.cli.components.options import WorkspaceOption, YesOption
from lazycloud.cli.components.output import (
    emit,
    emit_deleted,
    table,
)
from lazycloud.cli.components.prompts import confirm_destructive
from lazycloud.clients.api import pages
from lazycloud.contracts.api import Secret, SecretValue
from lazycloud.control import api_session

MASKED_SECRET_VALUE = "********"

secret_app = typer.Typer(help="Manage secrets.")

NameArgument = Annotated[str, typer.Argument(metavar="NAME", help="Name of the secret.")]
ValueArgument = Annotated[str, typer.Argument(metavar="VALUE", help="Value to store.")]


@secret_app.command("list", help="List secret names and update times.")
def secret_list(
    ctx: typer.Context,
    workspace: WorkspaceOption = None,
) -> None:
    client, selected = api_session(workspace)
    secrets = [
        item
        for page in pages(lambda cursor: client.list_secrets(selected, cursor=cursor, limit=100))
        for item in page.secrets
    ]
    rows = [[item.name, timestamp(item.updated_at)] for item in secrets]
    emit(
        ctx,
        payload=[_secret_payload(item) for item in secrets],
        view=table("Secrets", ["name", "updated"], rows),
    )


@secret_app.command("create", help="Create a secret.")
def secret_create(
    ctx: typer.Context,
    name: NameArgument,
    value: ValueArgument,
    workspace: WorkspaceOption = None,
) -> None:
    client, selected = api_session(workspace)
    secret = client.set_secret(selected, name, value, exists=False)
    emit(
        ctx,
        payload=_secret_payload(secret),
        view=notice_card(f"Created {secret.name}.", tone="success"),
    )


@secret_app.command("update", help="Replace a secret value.")
def secret_update(
    ctx: typer.Context,
    name: NameArgument,
    value: ValueArgument,
    workspace: WorkspaceOption = None,
) -> None:
    client, selected = api_session(workspace)
    secret = client.set_secret(selected, name, value, exists=True)
    emit(
        ctx,
        payload=_secret_payload(secret),
        view=notice_card(f"Updated {name}.", tone="success"),
    )


@secret_app.command("delete", help="Delete a secret.")
def secret_delete(
    ctx: typer.Context,
    name: NameArgument,
    yes: YesOption = False,
    workspace: WorkspaceOption = None,
) -> None:
    confirm_destructive(
        ctx,
        subject=f"secret delete `{name}`",
        consequence="Workloads that name this secret cannot deploy or start without it.",
        yes=yes,
    )
    client, selected = api_session(workspace)
    client.delete_secret(selected, name)
    emit_deleted(ctx, name, key="name")


@secret_app.command("show", help="Show a secret, masked unless explicitly revealed.")
def secret_show(
    ctx: typer.Context,
    name: NameArgument,
    reveal: Annotated[
        bool,
        typer.Option("--reveal", help="Print the secret value."),
    ] = False,
    workspace: WorkspaceOption = None,
) -> None:
    client, selected = api_session(workspace)
    secret: Secret | SecretValue
    used_by: dict[str, object] = {}
    if reveal:
        secret = client.get_secret_value(selected, name)
        payload = secret.model_dump(mode="json")
    else:
        secret = client.get_secret(selected, name)
        payload = _secret_payload(secret)
        used_by = {"used by": [f"{item.app}.{item.name}" for item in secret.used_by]}
    emit(
        ctx,
        payload=payload,
        view=result_card(
            to_json_value(
                {
                    "name": secret.name,
                    "value": payload["value"],
                    "updated": timestamp(secret.updated_at),
                    **used_by,
                }
            ),
        ),
    )


def _secret_payload(secret: Secret) -> dict[str, object]:
    payload: dict[str, object] = secret.model_dump(mode="json")
    payload["value"] = MASKED_SECRET_VALUE
    return payload


__all__ = ["secret_app"]
