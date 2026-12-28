from __future__ import annotations

from typing import Annotated

import typer

from lazycloud._terminal.cards import notice_card, result_card
from lazycloud._terminal.formatting import timestamp
from lazycloud.cli.components.ids import parse_id
from lazycloud.cli.components.options import LimitOption, WorkspaceOption, YesOption
from lazycloud.cli.components.output import (
    emit,
    emit_deleted,
    emit_list,
    emit_rows,
    first_rows,
    table,
)
from lazycloud.cli.components.prompts import confirm_destructive
from lazycloud.clients.api import pages
from lazycloud.contracts.api import WebhookEvent
from lazycloud.control import api_session

webhook_app = typer.Typer(help="Manage webhooks that receive task and deploy events.")

ALL_APPS = "all apps"


def _webhook_id(value: str) -> str:
    return parse_id(value, "WEBHOOK_ID")


WebhookIdArgument = Annotated[
    str,
    typer.Argument(
        metavar="WEBHOOK_ID",
        help="ID of the webhook.",
        callback=_webhook_id,
    ),
]
EnabledOption = Annotated[
    bool | None, typer.Option("--enable/--disable", help="Whether it receives events.")
]


@webhook_app.command("list", help="List webhooks and the events they receive.")
def webhook_list(
    ctx: typer.Context,
    workspace: WorkspaceOption = None,
) -> None:
    client, selected = api_session(workspace)
    webhooks = [
        item
        for page in pages(lambda cursor: client.list_webhooks(selected, cursor=cursor, limit=100))
        for item in page.webhooks
    ]
    rows: list[list[object]] = [
        [
            item.id,
            item.url,
            ", ".join(app.root for app in item.apps) or ALL_APPS,
            ", ".join(event.value for event in item.events),
            item.enabled,
        ]
        for item in webhooks
    ]
    emit_list(ctx, webhooks, table("Webhooks", ["id", "url", "apps", "events", "enabled"], rows))


@webhook_app.command("create", help="Create a webhook that receives the given events.")
def webhook_create(
    ctx: typer.Context,
    url: Annotated[str, typer.Argument(metavar="URL", help="Where to send events.")],
    events: Annotated[
        list[WebhookEvent],
        typer.Option("--event", help="An event to send; repeat for several."),
    ],
    apps: Annotated[
        list[str] | None,
        typer.Option("--app", help="Only send events from this app; repeat for several."),
    ] = None,
    description: Annotated[
        str | None, typer.Option("--description", help="What it is for.")
    ] = None,
    enabled: EnabledOption = None,
    workspace: WorkspaceOption = None,
) -> None:
    client, selected = api_session(workspace)
    webhook = client.create_webhook(
        selected,
        url,
        events,
        apps=apps,
        description=description,
        enabled=enabled,
    )
    emit(
        ctx,
        payload=webhook.model_dump(mode="json"),
        view=notice_card(f"Created webhook {webhook.id}.", tone="success"),
    )


@webhook_app.command("update", help="Change a webhook's URL, events, apps, or state.")
def webhook_update(
    ctx: typer.Context,
    webhook_id: WebhookIdArgument,
    url: Annotated[str | None, typer.Option("--url", help="Send events here instead.")] = None,
    events: Annotated[
        list[WebhookEvent] | None,
        typer.Option("--event", help="Replace the events; repeat for several."),
    ] = None,
    apps: Annotated[
        list[str] | None,
        typer.Option("--app", help="Replace the apps; repeat for several."),
    ] = None,
    all_apps: Annotated[
        bool, typer.Option("--all-apps", help="Send events from every app.")
    ] = False,
    description: Annotated[
        str | None, typer.Option("--description", help="What it is for.")
    ] = None,
    enabled: EnabledOption = None,
    workspace: WorkspaceOption = None,
) -> None:
    if apps and all_apps:
        raise typer.BadParameter("choose only one of --app or --all-apps")
    client, selected = api_session(workspace)
    updated = client.update_webhook(
        selected,
        webhook_id,
        url=url,
        apps=[] if all_apps else (apps or None),
        events=events or None,
        description=description,
        enabled=enabled,
    )
    emit(
        ctx,
        payload=updated.model_dump(mode="json"),
        view=notice_card(f"Updated webhook {updated.id}.", tone="success"),
    )


@webhook_app.command("delete", help="Delete a webhook.")
def webhook_delete(
    ctx: typer.Context,
    webhook_id: WebhookIdArgument,
    yes: YesOption = False,
    workspace: WorkspaceOption = None,
) -> None:
    confirm_destructive(
        ctx,
        subject=f"webhook delete `{webhook_id}`",
        consequence="Its URL stops receiving events and its delivery history is deleted.",
        yes=yes,
    )
    client, selected = api_session(workspace)
    client.delete_webhook(selected, webhook_id)
    emit_deleted(ctx, webhook_id, key="id", notice=f"Deleted webhook {webhook_id}.")


@webhook_app.command("test", help="Send a webhook.test event to a webhook.")
def webhook_test(
    ctx: typer.Context,
    webhook_id: WebhookIdArgument,
    workspace: WorkspaceOption = None,
) -> None:
    client, selected = api_session(workspace)
    delivery = client.test_webhook(selected, webhook_id)
    emit(
        ctx,
        payload=delivery.model_dump(mode="json"),
        view=result_card(
            {"delivery": delivery.id, "status": delivery.state.value},
            message=f"Queued a test delivery; `lazycloud webhook deliveries {webhook_id}` "
            "shows how it went.",
        ),
    )


@webhook_app.command("deliveries", help="List a webhook's recent deliveries, newest first.")
def webhook_deliveries(
    ctx: typer.Context,
    webhook_id: WebhookIdArgument,
    limit: LimitOption = 50,
    workspace: WorkspaceOption = None,
) -> None:
    client, selected = api_session(workspace)
    deliveries = first_rows(
        lambda cursor, size: client.list_webhook_deliveries(
            selected, webhook_id, limit=size, cursor=cursor
        ),
        lambda page: page.deliveries,
        limit,
        page_size=100,
    )
    rows: list[list[object]] = [
        [
            timestamp(item.created_at),
            item.event,
            item.state,
            item.attempts,
            item.response_status,
            item.last_error,
        ]
        for item in deliveries.items
    ]
    columns = ["created", "event", "status", "attempts", "response", "last error"]
    emit_rows(ctx, deliveries, table("Deliveries", columns, rows))


__all__ = ["webhook_app"]
