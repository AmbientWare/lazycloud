from __future__ import annotations

from typing import Annotated, Literal

import typer

from lazycloud._terminal.cards import notice_card
from lazycloud.cli.components.errors import ClientError
from lazycloud.cli.components.options import YesOption
from lazycloud.cli.components.output import emit, emit_deleted, emit_list, table
from lazycloud.cli.components.prompts import confirm_destructive
from lazycloud.clients.api import ApiClient
from lazycloud.config import ClientProfile, ConfigError, get_profile, set_profile, settings
from lazycloud.contracts.api import WorkspaceState
from lazycloud.control import api_client, resolve_control_client_config
from lazycloud.exceptions import ApiConnectionError, ApiError

workspace_app = typer.Typer(help="Manage workspaces.")

NameArgument = Annotated[str, typer.Argument(metavar="NAME", help="Name of the workspace.")]


def _workspace_client() -> ApiClient:
    return api_client(resolve_control_client_config())


def _save_workspace(profile: ClientProfile, name: str) -> None:
    stored = get_profile(profile.name, apply_env=False)
    set_profile(
        stored.model_copy(update={"workspace": name}),
        activate=False,
    )


def _require_cloud_supported(cloud: str | None) -> Literal["aws"] | None:
    if cloud is None:
        return None
    if cloud != "aws":
        raise ClientError(f"unsupported cloud {cloud!r}; connected clouds: aws")
    return "aws"


def _require_profile_workspace() -> None:
    selected = settings().workspace.strip()
    if not selected:
        return
    raise ClientError(
        f"LAZYCLOUD_WORKSPACE is selecting {selected} instead of the active profile",
        type="workspace_environment_override",
        title="Workspace set by environment",
        hint="Unset LAZYCLOUD_WORKSPACE before changing the profile workspace.",
    )


def _selection_error(
    *,
    title: str,
    message: str,
    workspace: str,
) -> ClientError:
    return ClientError(
        message,
        type="profile_update_failed",
        title=title,
        hint=f"Fix the profile config, then run `lazycloud workspace use {workspace}`.",
    )


@workspace_app.command("list", help="List accessible workspaces.")
def workspace_list(ctx: typer.Context) -> None:
    with _workspace_client() as client:
        workspaces = client.me().workspaces
    current = get_profile().workspace
    rows = [
        [
            workspace.name
            if workspace.state is WorkspaceState.active
            else f"{workspace.name} ({workspace.state.value})",
            "yes" if workspace.name == current else "",
        ]
        for workspace in sorted(workspaces, key=lambda item: item.name)
    ]
    emit_list(ctx, workspaces, table("Workspaces", ["name", "current"], rows))


@workspace_app.command(
    "create",
    help="Create and select a workspace you own. Your plan sets how many you can own.",
)
def workspace_create(
    ctx: typer.Context,
    name: NameArgument,
    cloud: Annotated[
        str | None,
        typer.Option(
            "--cloud",
            help=(
                "Create the workspace in your connected cloud account instead of LazyCloud. "
                "Its compute and volumes live there for good. Accepts: aws."
            ),
        ),
    ] = None,
) -> None:
    _require_profile_workspace()
    location = _require_cloud_supported(cloud)
    profile = get_profile()
    with _workspace_client() as client:
        workspace = client.create_workspace(name, cloud=location)
    try:
        _save_workspace(profile, workspace.name)
    except (ConfigError, OSError) as exc:
        raise _selection_error(
            title="Workspace created",
            message=f"Created {workspace.name}, but the CLI could not select it",
            workspace=workspace.name,
        ) from exc
    emit(
        ctx,
        payload=workspace.model_dump(mode="json"),
        view=notice_card(
            f"Using {workspace.name}.",
            title="Workspace created",
            tone="success",
        ),
    )


@workspace_app.command("use", help="Select the workspace used by later commands.")
def workspace_use(ctx: typer.Context, name: NameArgument) -> None:
    _require_profile_workspace()
    profile = get_profile()
    with _workspace_client() as client:
        try:
            workspace = client.get_workspace(name)
        except ApiError as exc:
            if exc.status_code not in (403, 404):
                raise
            raise ClientError(
                f"Workspace not found: {name}",
                type="not_found",
                title="Workspace not found",
            ) from exc
    try:
        _save_workspace(profile, workspace.name)
    except (ConfigError, OSError) as exc:
        raise _selection_error(
            title="Workspace not selected",
            message=f"Could not select {workspace.name}",
            workspace=workspace.name,
        ) from exc
    payload = workspace.model_dump(mode="json")
    payload["current"] = True
    emit(
        ctx,
        payload=payload,
        view=notice_card(
            f"Using {workspace.name}.",
            tone="success",
        ),
    )


@workspace_app.command("rename", help="Rename a workspace.")
def workspace_rename(
    ctx: typer.Context,
    name: NameArgument,
    new_name: Annotated[str, typer.Argument(metavar="NEW_NAME", help="Its new name.")],
) -> None:
    profile = get_profile()
    with _workspace_client() as client:
        workspace = client.rename_workspace(name, new_name)
    try:
        if get_profile(profile.name, apply_env=False).workspace == name:
            _save_workspace(profile, workspace.name)
    except (ConfigError, OSError) as exc:
        raise _selection_error(
            title="Workspace renamed",
            message=f"Renamed the workspace to {workspace.name}, but the CLI profile is unchanged",
            workspace=workspace.name,
        ) from exc
    emit(
        ctx,
        payload=workspace.model_dump(mode="json"),
        view=notice_card(
            f"{name} is now {workspace.name}.",
            title="Workspace renamed",
            tone="success",
        ),
    )


@workspace_app.command(
    "delete",
    help="Permanently delete a workspace you own.",
)
def workspace_delete(
    ctx: typer.Context,
    name: NameArgument,
    yes: YesOption = False,
) -> None:
    profile = get_profile()
    current = profile.workspace
    if current == name:
        _require_profile_workspace()
    confirm_destructive(
        ctx,
        subject=f"workspace delete `{name}`",
        consequence=(
            "This permanently deletes its access tokens, configuration, and owned resources."
        ),
        confirmation=name,
        confirmation_label="Workspace name",
        yes=yes,
    )
    with _workspace_client() as client:
        deleted = client.delete_workspace(name)
        fallback = ""
        if current == name:
            recovery_workspace = "default"
            try:
                remaining = sorted(
                    (
                        item
                        for item in client.me().workspaces
                        if item.state is WorkspaceState.active and item.name != name
                    ),
                    key=lambda item: item.name,
                )
                workspace = next((item for item in remaining if item.name == "default"), None)
                workspace = workspace or (remaining[0] if remaining else None)
                if workspace is None:
                    raise ValueError("no active workspace remains")
                fallback = workspace.name
                recovery_workspace = fallback
                _save_workspace(profile, fallback)
            except (ConfigError, ApiError, ApiConnectionError, OSError, ValueError) as exc:
                raise _selection_error(
                    title="Workspace deleted",
                    message=f"Deleted {name}, but the CLI could not select a remaining workspace",
                    workspace=recovery_workspace,
                ) from exc
    emit_deleted(
        ctx,
        name,
        key="name",
        notice=f"Deleted {name}; its data is removed in the background."
        + (f" Using {fallback}." if fallback else ""),
        state=deleted.state.value,
        current=fallback or current,
    )


__all__ = ["workspace_app"]
