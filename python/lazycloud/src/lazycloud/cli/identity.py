from __future__ import annotations

import socket
import time
from collections.abc import Callable
from dataclasses import dataclass, field
from enum import StrEnum
from time import monotonic
from typing import Annotated

import typer
from pydantic import SecretStr

from lazycloud._terminal.cards import notice_card, result_card
from lazycloud._terminal.streams import error_console
from lazycloud.cli.components.errors import ClientError
from lazycloud.cli.components.options import WorkspaceOption, YesOption
from lazycloud.cli.components.output import emit, emit_deleted, table
from lazycloud.cli.components.prompts import confirm_destructive
from lazycloud.clients.api import ApiClient
from lazycloud.config import (
    DEFAULT_PROFILE,
    ClientProfile,
    ConfigError,
    activate_profile,
    active_profile_name,
    delete_profile,
    get_profile,
    list_profiles,
    set_profile,
    settings,
)
from lazycloud.contracts.api import (
    DeviceLogin,
    DeviceTokenStatus,
    Me,
    WorkspaceRole,
    WorkspaceState,
)
from lazycloud.control import endpoint_url
from lazycloud.exceptions import ApiConnectionError, ApiError

profile_app = typer.Typer(help="Manage the endpoints, workspaces and tokens saved here.")

NameArgument = Annotated[str, typer.Argument(metavar="NAME", help="Name of the profile.")]
OptionalNameArgument = Annotated[
    str | None,
    typer.Argument(metavar="NAME", help="Name of the profile; the active one when left out."),
]
ProfileOption = Annotated[
    str | None, typer.Option("--profile", help="Profile to save; the active one when left out.")
]
TokenOption = Annotated[str | None, typer.Option("--token", help="Access token to save.")]
TlsOption = Annotated[
    bool | None,
    typer.Option("--tls/--no-tls", help="Use HTTPS when the endpoint names no scheme."),
]
ActivateOption = Annotated[
    bool, typer.Option("--activate/--no-activate", help="Make the profile the active one.")
]

DEVICE_LOGIN_TIMEOUT_SECONDS = 900.0


class DeviceLoginError(RuntimeError):
    pass


@dataclass(frozen=True, slots=True)
class DeviceLoginResult:
    token: str = field(repr=False)


def resolve_login_endpoint(endpoint: str | None, existing: ClientProfile) -> str:
    flag = (endpoint or "").strip()
    if flag:
        return flag
    env_endpoint = settings().endpoint.strip()
    if env_endpoint:
        return env_endpoint
    return existing.resolved_endpoint()


class LoginTokenSource(StrEnum):
    Provided = "provided"
    Environment = "environment"
    Device = "device"


def resolve_login_token(token: str | None) -> tuple[str, LoginTokenSource]:
    if token is not None:
        if _requests_device_login(token):
            return "", LoginTokenSource.Device
        return token.strip(), LoginTokenSource.Provided
    environment_token = settings().token.strip()
    if environment_token:
        return environment_token, LoginTokenSource.Environment
    return "", LoginTokenSource.Device


def _requests_device_login(token: str) -> bool:
    return not token.strip()


def device_login_client_name() -> str:
    hostname = socket.gethostname().strip()
    return f"cli@{hostname}" if hostname else "cli"


def device_login(
    endpoint: str,
    *,
    client_name: str,
    announce: Callable[[DeviceLogin], None],
    sleep: Callable[[float], None] | None = None,
    timeout_seconds: float = DEVICE_LOGIN_TIMEOUT_SECONDS,
) -> DeviceLoginResult:
    with ApiClient(endpoint=endpoint, token="") as client:
        try:
            started = client.start_device_login(client_name)
            announce(started)
            deadline = monotonic() + min(timeout_seconds, float(started.expires_in_seconds))
            interval = float(max(started.poll_interval_seconds, 1))
            while monotonic() < deadline:
                (sleep or time.sleep)(interval)
                claim = client.poll_device_login(started.device_code)
                interval = float(max(claim.poll_interval_seconds, 1))
                if claim.status in (DeviceTokenStatus.pending, DeviceTokenStatus.slow_down):
                    continue
                if claim.status is DeviceTokenStatus.approved and claim.token:
                    return DeviceLoginResult(token=claim.token)
                msg = (
                    "The sign-in request was denied."
                    if claim.status is DeviceTokenStatus.denied
                    else "The sign-in code expired."
                )
                raise DeviceLoginError(msg)
        except ApiConnectionError as exc:
            msg = f"Could not sign in: {exc}"
            raise DeviceLoginError(msg) from exc
    msg = "The sign-in code expired."
    raise DeviceLoginError(msg)


def announce_device_login(
    started: DeviceLogin,
    *,
    profile: str,
    endpoint: str,
) -> None:
    error_console.print(
        notice_card(
            f"Profile {profile} at {endpoint}\n\nOpen {started.verification_uri_complete}",
            title="Sign in to lazycloud",
            hint=(
                f"Confirm code {started.user_code}. "
                f"It expires in {started.expires_in_seconds // 60} minutes. "
                "Wrong control plane? Pass --endpoint or activate another profile."
            ),
        )
    )


def select_workspace(client: ApiClient, me: Me, requested: str) -> str:
    active = [ws for ws in me.workspaces if ws.state is WorkspaceState.active]
    names = [ws.name for ws in active]
    if requested:
        if requested in names:
            return requested
        try:
            client.get_workspace(requested)
        except ApiError as exc:
            if exc.status_code not in (403, 404):
                raise
            reachable = ", ".join(names) or "none"
            raise ClientError(
                f"The token does not reach workspace {requested}.",
                type="login_failed",
                title="Login failed",
                hint=f"Workspaces this token reaches: {reachable}.",
            ) from exc
        return requested
    owned = sorted(
        (ws for ws in active if ws.role is WorkspaceRole.owner), key=lambda ws: ws.created_at
    )
    if owned:
        return owned[0].name
    if len(names) == 1:
        return names[0]
    raise ClientError(
        "Choose a workspace for this profile.",
        type="login_failed",
        title="Login failed",
        hint=f"Pass --workspace with one of: {', '.join(names) or 'none'}.",
    )


def login(
    ctx: typer.Context,
    profile: ProfileOption = None,
    endpoint: Annotated[
        str | None,
        typer.Option(
            "--endpoint",
            help=(
                "Control plane endpoint URL for self-hosting or local dev. Omit to "
                "use LAZYCLOUD_ENDPOINT, your stored profile, or the hosted default."
            ),
        ),
    ] = None,
    workspace: WorkspaceOption = None,
    token: TokenOption = None,
    tls: TlsOption = None,
    activate: ActivateOption = True,
) -> None:
    profile_name = _target_profile_name(profile)
    existing = _stored_profile_or_default(profile_name)
    selected_endpoint = resolve_login_endpoint(endpoint, existing)
    selected_tls = tls if tls is not None else existing.tls
    selected_token, token_source = resolve_login_token(token)
    selected_endpoint_url = endpoint_url(selected_endpoint, tls=selected_tls)
    if token_source is LoginTokenSource.Device:
        try:
            result = device_login(
                selected_endpoint_url,
                client_name=device_login_client_name(),
                announce=lambda started: announce_device_login(
                    started,
                    profile=profile_name,
                    endpoint=selected_endpoint_url,
                ),
            )
        except DeviceLoginError as exc:
            raise ClientError(
                str(exc),
                type="login_failed",
                title="Login failed",
            ) from exc
        selected_token = result.token

    with ApiClient(endpoint=selected_endpoint_url, token=selected_token) as client:
        me = client.me()
        selected_workspace = select_workspace(client, me, workspace or existing.workspace)
    saved = set_profile(
        ClientProfile(
            name=profile_name,
            endpoint=selected_endpoint,
            workspace=selected_workspace,
            token=SecretStr(selected_token),
            tls=selected_tls,
        ),
        activate=activate,
    )
    payload: dict[str, object] = {
        **profile_payload(saved),
        "activated": activate,
        "token_source": token_source.value,
    }
    emit(
        ctx,
        payload=payload,
        view=notice_card(
            f"Profile {saved.name} is active at {selected_endpoint_url}."
            if activate
            else (
                f"Saved profile {saved.name} for {selected_endpoint_url} without making it active."
            ),
            title="Signed in" if activate else "Profile saved",
            hint=("" if activate else f"Run `lazycloud profile use {saved.name}` to use it."),
            tone="success",
        ),
    )


@profile_app.command("list", help="List configured client profiles.")
def profile_list(ctx: typer.Context) -> None:
    profiles = list_profiles()
    active = _active_profile_name_or_default()
    rows = [
        [
            item.name,
            item.resolved_endpoint(),
            "yes" if item.name == active else "",
        ]
        for item in profiles
    ]
    emit(
        ctx,
        payload=[{**profile_payload(item), "active": item.name == active} for item in profiles],
        view=table("Profiles", ["name", "endpoint", "active"], rows),
    )


@profile_app.command("show", help="Show a profile, with what the environment changes in it.")
def profile_show(ctx: typer.Context, name: OptionalNameArgument = None) -> None:
    stored = get_profile(name, apply_env=False)
    profile = get_profile(name)
    overridden = sorted(
        key for key in ClientProfile.model_fields if getattr(profile, key) != getattr(stored, key)
    )

    def shown(key: str, value: str) -> str:
        return f"{value} (from the environment)" if key in overridden else value

    active = profile.name == _active_profile_name_or_default()
    emit(
        ctx,
        payload={
            **profile_payload(profile),
            "active": active,
            "from_environment": overridden,
        },
        view=result_card(
            {
                "name": profile.name,
                "active": "yes" if active else "no",
                "endpoint": shown("endpoint", profile.resolved_endpoint()),
                "workspace": shown("workspace", profile.workspace),
                "token": shown("token", "set" if profile.token.get_secret_value() else "not set"),
            },
        ),
    )


@profile_app.command(
    "set", help="Create or change a profile without checking it. `lazycloud login` checks it."
)
def profile_set(
    ctx: typer.Context,
    name: OptionalNameArgument = None,
    endpoint: Annotated[
        str | None, typer.Option("--endpoint", help="Control plane endpoint URL.")
    ] = None,
    workspace: WorkspaceOption = None,
    token: TokenOption = None,
    tls: TlsOption = None,
    activate: ActivateOption = True,
) -> None:
    profile_name = _target_profile_name(name)
    existing = _stored_profile_or_default(profile_name)
    updates: dict[str, object] = {}
    if endpoint is not None:
        updates["endpoint"] = endpoint
    if workspace is not None:
        updates["workspace"] = workspace
    if token is not None:
        updates["token"] = token
    if tls is not None:
        updates["tls"] = tls
    saved = set_profile(
        existing.model_copy(update=updates),
        activate=activate,
    )
    payload = profile_payload(saved)
    emit(
        ctx,
        payload=payload,
        view=notice_card(
            f"Profile {saved.name} is active."
            if activate
            else f"Saved profile {saved.name} without making it active.",
            tone="success",
        ),
    )


@profile_app.command("use", help="Make a profile the active one.")
def profile_use(ctx: typer.Context, name: NameArgument) -> None:
    profile = activate_profile(name)
    emit(
        ctx,
        payload={**profile_payload(profile), "active": True},
        view=notice_card(f"Using profile {profile.name}.", tone="success"),
    )


@profile_app.command("delete", help="Delete a profile and its saved token.")
def profile_delete(ctx: typer.Context, name: NameArgument, yes: YesOption = False) -> None:
    get_profile(name, apply_env=False)
    confirm_destructive(
        ctx,
        subject=f"Deleting profile {name}",
        consequence=f"Profile {name} and the token saved in it will be deleted.",
        yes=yes,
    )
    delete_profile(name)
    emit_deleted(ctx, name, key="name", notice=f"Deleted profile {name}.")


def _target_profile_name(name: str | None) -> str:
    if name:
        return name
    configured = settings().profile.strip()
    if configured:
        return configured
    return _active_profile_name_or_default()


def _active_profile_name_or_default() -> str:
    try:
        return active_profile_name()
    except ConfigError:
        return DEFAULT_PROFILE


def _stored_profile_or_default(name: str) -> ClientProfile:
    try:
        return get_profile(name, apply_env=False)
    except ConfigError:
        return ClientProfile(name=name)


def profile_payload(profile: ClientProfile, *, include_token: bool = False) -> dict[str, object]:
    payload = profile.model_dump(mode="json")
    token = profile.token.get_secret_value()
    payload["token"] = token if include_token else ("set" if token else "")
    return payload


__all__ = [
    "DeviceLoginError",
    "DeviceLoginResult",
    "LoginTokenSource",
    "announce_device_login",
    "device_login",
    "device_login_client_name",
    "login",
    "profile_app",
    "profile_payload",
    "resolve_login_endpoint",
    "resolve_login_token",
    "select_workspace",
]
