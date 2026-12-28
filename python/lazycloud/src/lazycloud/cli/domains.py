from __future__ import annotations

from typing import Annotated

import typer

from lazycloud._shared.serialization import to_json_value
from lazycloud._terminal.cards import notice_card, result_card
from lazycloud._terminal.formatting import timestamp
from lazycloud._terminal.streams import console
from lazycloud.cli.components.options import YesOption
from lazycloud.cli.components.output import (
    emit,
    emit_deleted,
    emit_list,
    json_output_enabled,
    table,
)
from lazycloud.cli.components.prompts import confirm_destructive
from lazycloud.clients.api import ApiClient
from lazycloud.clients.endpoints import create_domain, delete_domain, get_domain, list_domains
from lazycloud.contracts.api import Domain, DomainPhase
from lazycloud.control import api_client, resolve_control_client_config

domain_app = typer.Typer(help="Manage the domains your account serves from.")

HostnameArgument = Annotated[
    str, typer.Argument(metavar="HOSTNAME", help="The domain, as app.example.com.")
]


def _client() -> ApiClient:
    return api_client(resolve_control_client_config(timeout_seconds=30))


def _show(ctx: typer.Context, domain: Domain) -> None:
    summary: dict[str, object] = {
        "hostname": domain.hostname,
        "status": domain.phase.value,
    }
    if domain.verified_at is not None:
        summary["verified"] = domain.verified_at.isoformat()
    emit(
        ctx,
        payload=domain.model_dump(mode="json"),
        view=result_card(to_json_value(summary)),
    )
    _show_what_is_missing(ctx, domain)


def _show_what_is_missing(ctx: typer.Context, domain: Domain) -> None:
    if json_output_enabled(ctx):
        return
    if domain.error_message:
        console.print(notice_card(domain.error_message, title="Domain error", tone="warning"))
    if domain.phase is not DomainPhase.ready and domain.cname_target:
        _print_dns_record(domain)


def _print_dns_record(domain: Domain) -> None:
    console.print(
        table(
            "DNS record",
            ["type", "name", "target"],
            [["CNAME", domain.hostname, domain.cname_target]],
            title="DNS record",
        )
    )
    if domain.required_records:
        console.print(
            table(
                "Ownership records",
                ["type", "name", "value"],
                [[r.type, r.name, r.value] for r in domain.required_records],
                title="Ownership records",
            )
        )


@domain_app.command("create", help="Create a domain, then point it here with the CNAME shown.")
def domain_create(ctx: typer.Context, hostname: HostnameArgument) -> None:
    created = create_domain(_client(), hostname)
    emit(
        ctx,
        payload=created.model_dump(mode="json"),
        view=notice_card(
            f"{created.hostname} is {created.phase.value.replace('_', ' ')}.",
            title="Domain created",
            hint=f"Run `lazycloud domain show {created.hostname}` to check it.",
            tone="success" if created.phase is DomainPhase.ready else "info",
        ),
    )
    _show_what_is_missing(ctx, created)


@domain_app.command("list", help="List domains.")
def domain_list(ctx: typer.Context) -> None:
    domains = list_domains(_client())
    rows = [[item.hostname, item.phase.value, timestamp(item.created_at)] for item in domains]
    emit_list(ctx, domains, table("Domains", ["hostname", "status", "created"], rows))


@domain_app.command("show", help="Show one domain and the DNS records it still needs.")
def domain_show(ctx: typer.Context, hostname: HostnameArgument) -> None:
    _show(ctx, get_domain(_client(), hostname))


@domain_app.command("delete", help="Delete a domain and its certificate.")
def domain_delete(ctx: typer.Context, hostname: HostnameArgument, yes: YesOption = False) -> None:
    confirm_destructive(
        ctx,
        subject=f"domain delete `{hostname}`",
        consequence=f"Workloads stop answering on {hostname} and its certificate is discarded.",
        yes=yes,
    )
    delete_domain(_client(), hostname)
    emit_deleted(ctx, hostname, key="name")


__all__ = ["domain_app"]
