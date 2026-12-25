from __future__ import annotations

from collections.abc import Sequence
from pathlib import Path
from typing import Annotated, Any
from uuid import UUID

import typer
from pydantic import JsonValue

from lazycloud._shared.deployments import DeploymentKind
from lazycloud._shared.errors import InvalidInputError
from lazycloud._terminal.cards import notice_card, result_card
from lazycloud._terminal.formatting import short_id
from lazycloud.abstractions.pod import start_instance
from lazycloud.abstractions.serve import read_serve_preview
from lazycloud.abstractions.shell import Shell, ShellSession
from lazycloud.cli.apps import app_name
from lazycloud.cli.components.context import current_workspace
from lazycloud.cli.components.options import DeploymentAppOption, WorkspaceOption
from lazycloud.cli.components.output import (
    emit,
    json_output_enabled,
    parse_json_argument,
    table,
)
from lazycloud.cli.components.progress import ConnectingIndicator, command_terminal
from lazycloud.cli.components.results import emit_result
from lazycloud.cli.control import api_session, workloads
from lazycloud.clients.api import ApiClient
from lazycloud.contracts.api import (
    ClientContract,
    Deployment,
    DeploymentPlan,
    ParameterKind,
    PodKind,
    Release,
)
from lazycloud.control import control_workspace_scope
from lazycloud.env import is_local
from lazycloud.exceptions import ProgramError
from lazycloud.programs import AppFunctions, WorkloadDefinition, deployed_apps, load_program
from lazycloud.session.calls import FunctionCaller
from lazycloud.session.deployment import (
    DeploymentClient,
    DeploymentRefusedError,
    deploy_functions,
    plan_request,
    prepare_release,
)
from lazycloud.terminal import Terminal
from lazycloud.terminal_shell import InteractiveShell

RUN_KINDS = frozenset({DeploymentKind.Function, DeploymentKind.Pod})

deployment_app = typer.Typer(help="Manage deployments.")


def deploy(
    ctx: typer.Context,
    handler: Annotated[
        list[str],
        typer.Argument(help="Python modules or files, or directories of Go main packages."),
    ],
    prune: Annotated[
        bool,
        typer.Option(
            "--prune", "-p", help="Remove workloads omitted from the complete app definition."
        ),
    ] = False,
    diff: Annotated[
        bool, typer.Option("--diff", "-d", help="Preview deployment actions without deploying.")
    ] = False,
    workspace: WorkspaceOption = None,
    source_root: Annotated[str | None, typer.Option("--source-root")] = None,
) -> None:
    terminal = command_terminal()
    with control_workspace_scope(workspace or ""):
        selected = [load_program(reference, terminal=terminal) for reference in handler]
        single = next((item.workload for item in selected if item.workload is not None), None)
        if len(selected) > 1 and single is not None:
            raise typer.BadParameter("multiple references must select complete apps")
        if prune and single is not None:
            raise typer.BadParameter("--prune requires complete apps")
        targets = deployed_apps(
            (app for item in selected for app in item.definitions()), prune=prune
        )
        if not targets:
            raise ProgramError(f"{', '.join(handler)} defines no app")
        client, selected_workspace = api_session(workspace=workspace, timeout_seconds=60)
        if diff:
            _emit_deployment_plans(
                ctx, [_plan(client, selected_workspace, target) for target in targets]
            )
            return
        deployments = deploy_functions(
            targets,
            client=client,
            workspace=selected_workspace,
            source_root=source_root,
            terminal=terminal,
        )
    if single is None:
        _emit_app_deployments(ctx, targets, deployments)
        return
    (deployment,) = deployments
    release = next(item for item in deployment.releases if item.name == single.resource_name)
    emit(
        ctx,
        payload=deployment.model_dump(mode="json"),
        view=result_card(
            _release_summary(handler[0], release), title="Deployment created", tone="success"
        ),
    )


def _release_summary(name: str, release: Release) -> dict[str, JsonValue]:
    summary: dict[str, JsonValue] = {"name": name}
    if release.version is not None:
        summary["version"] = release.version
    if release.url:
        summary["url"] = release.url
    spec = release.spec
    if spec.pod is not None and spec.pod.kind is not PodKind.sandbox:
        summary["role"] = "service" if spec.pod.kind is PodKind.pod else spec.pod.kind.value
        if spec.keep_warm_seconds is not None:
            summary["keep_warm"] = (
                "always" if spec.keep_warm_seconds == -1 else f"{spec.keep_warm_seconds}s"
            )
        summary["preemptible"] = spec.placement.preemptible if spec.placement else True
    return summary


def _plan(client: ApiClient, workspace: str, target: AppFunctions) -> DeploymentPlan:
    return client.plan_deployment(workspace, target.app, plan_request(target))


def _emit_deployment_plans(ctx: typer.Context, plans: list[DeploymentPlan]) -> None:
    payload: JsonValue = (
        plans[0].model_dump(mode="json")
        if len(plans) == 1
        else {"apps": [plan.model_dump(mode="json") for plan in plans]}
    )
    emit(
        ctx,
        payload=payload,
        view=table(
            "deployment actions",
            ["App", "Kind", "Workload", "Action", "Existing versions"],
            [
                [plan.app, item.kind, item.name, item.action, item.versions]
                for plan in plans
                for item in plan.items
            ],
        ),
    )
    refusals = [refusal for plan in plans for item in plan.items for refusal in item.refusals or ()]
    if refusals:
        raise DeploymentRefusedError(refusals)


def _emit_app_deployments(
    ctx: typer.Context, targets: Sequence[AppFunctions], deployments: Sequence[Deployment]
) -> None:
    summaries: list[JsonValue] = []
    for target, deployment in zip(targets, deployments, strict=True):
        summary: dict[str, JsonValue] = {
            "app": deployment.app.name,
            "workloads": len(deployment.releases),
        }
        urls: list[JsonValue] = [release.url for release in deployment.releases if release.url]
        if urls:
            summary["urls"] = urls
        devboxes: list[JsonValue] = [
            release.name
            for release in deployment.releases
            if release.spec.pod is not None and release.spec.pod.kind is PodKind.devbox
        ]
        if devboxes:
            summary["devboxes"] = devboxes
        if target.prune:
            summary["removed_versions"] = deployment.removed_versions
        summaries.append(summary)
    payload: JsonValue = (
        deployments[0].model_dump(mode="json")
        if len(deployments) == 1
        else {"apps": [item.model_dump(mode="json") for item in deployments]}
    )
    emit(
        ctx,
        payload=payload,
        view=result_card(
            summaries[0] if len(summaries) == 1 else summaries,
            title="App deployed" if len(summaries) == 1 else "Apps deployed",
            tone="success",
        ),
    )


@deployment_app.command("list", help="List deployments, optionally filtered by app.")
def deployment_list(
    ctx: typer.Context,
    app: Annotated[str | None, typer.Option("--app")] = None,
    limit: Annotated[int, typer.Option("--limit", min=1)] = 100,
    workspace: WorkspaceOption = None,
) -> None:
    client, selected_workspace = api_session(workspace=workspace)
    selected_app = app_name(client, selected_workspace, app) if app else None
    deployments = DeploymentClient(workspace=selected_workspace, client=client).list(
        app=selected_app, limit=limit
    )
    rows: list[list[Any]] = [
        [item.name, item.kind, item.version, item.state.value] for item in deployments
    ]
    emit(
        ctx,
        payload=[item.model_dump(mode="json") for item in deployments],
        view=table("Deployments", ["name", "kind", "version", "status"], rows),
    )


@deployment_app.command("stop", help="Stop one or more deployments.")
def deployment_stop(
    ctx: typer.Context,
    deployment_ids_or_names: Annotated[list[str], typer.Argument()],
    app: DeploymentAppOption = None,
    workspace: WorkspaceOption = None,
) -> None:
    deployments = DeploymentClient(workspace=workspace)
    responses: list[JsonValue] = [
        deployments.stop(reference, app=app).model_dump(mode="json")
        for reference in deployment_ids_or_names
    ]
    emit(
        ctx,
        payload=responses,
        view=notice_card(
            f"Stopped {len(responses)} deployment{'s' if len(responses) != 1 else ''}.",
            tone="success",
        ),
    )


@deployment_app.command("start", help="Start a stopped deployment.")
def deployment_start(
    ctx: typer.Context,
    deployment_id_or_name: str,
    app: DeploymentAppOption = None,
    workspace: WorkspaceOption = None,
) -> None:
    response = DeploymentClient(workspace=workspace).start(deployment_id_or_name, app=app)
    emit(
        ctx,
        payload=response.model_dump(mode="json"),
        view=notice_card(f"Started {response.name}.", tone="success"),
    )


@deployment_app.command("scale", help="Set a deployment's container count.")
def deployment_scale(
    ctx: typer.Context,
    deployment_id_or_name: str,
    containers: Annotated[int, typer.Option("--containers", min=0)],
    app: DeploymentAppOption = None,
    workspace: WorkspaceOption = None,
) -> None:
    response = DeploymentClient(workspace=workspace).scale(
        deployment_id_or_name, containers, app=app
    )
    emit(
        ctx,
        payload=response.model_dump(mode="json"),
        view=notice_card(f"Set {response.name} to {containers} containers.", tone="success"),
    )


@deployment_app.command("delete", help="Delete a deployment.")
def deployment_delete(
    ctx: typer.Context,
    deployment_id_or_name: str,
    app: DeploymentAppOption = None,
    workspace: WorkspaceOption = None,
) -> None:
    DeploymentClient(workspace=workspace).delete(deployment_id_or_name, app=app)
    emit(
        ctx,
        payload={"deployment_id": deployment_id_or_name, "deleted": True},
        view=notice_card(f"Deleted {deployment_id_or_name}.", tone="success"),
    )


def run(
    ctx: typer.Context,
    command: Annotated[list[str] | None, typer.Argument()] = None,
    workspace: WorkspaceOption = None,
    output: Annotated[
        Path | None,
        typer.Option(
            "--output",
            help="Save the result to a .json or .txt file.",
            dir_okay=False,
            writable=True,
        ),
    ] = None,
) -> None:
    if not command:
        raise typer.BadParameter("handler is required")
    reference, *arguments = command
    terminal = command_terminal()
    with control_workspace_scope(workspace or ""):
        workload = load_program(reference, terminal=terminal).only("run", RUN_KINDS)
        result = (
            _start_pod(workload, arguments, workspace=workspace, terminal=terminal)
            if workload.kind is DeploymentKind.Pod
            else _call_function(workload, arguments, workspace=workspace, terminal=terminal)
        )
    emit_result(ctx, result, output=output)


def _start_pod(
    workload: WorkloadDefinition, command: list[str], *, workspace: str | None, terminal: Terminal
) -> JsonValue:
    client = workloads(workspace=workspace, timeout_seconds=60)
    release = prepare_release(
        workload, client=client.api, workspace=client.workspace, terminal=terminal
    )
    instance = start_instance(client, str(release.id), command=command)
    return {
        "container_id": instance.container_id,
        "release_id": instance.stub_id,
        "url": instance.url,
        "timeout_seconds": instance.timeout_seconds,
        "expires_at": instance.expires_at.isoformat() if instance.expires_at else None,
    }


def _call_function(
    workload: WorkloadDefinition,
    arguments: list[str],
    *,
    workspace: str | None,
    terminal: Terminal,
) -> JsonValue:
    """Call the function's running preview, or else a release of the working tree.

    Inside a container it calls the active release.
    """
    values = _call_arguments(workload, arguments)
    client, selected = api_session(workspace=workspace, timeout_seconds=60)
    release: UUID | None = None
    if is_local():
        preview = read_serve_preview(
            kind=workload.kind.value,
            name=workload.resource_name,
            app=workload._app_slug,
            workspace=selected,
            endpoint=client.endpoint,
            client=client,
        )
        release = (
            UUID(preview.preview_id)
            if preview is not None
            else prepare_release(workload, client=client, workspace=selected, terminal=terminal).id
        )
    caller = FunctionCaller[JsonValue](
        client,
        selected,
        workload._app_slug,
        workload.resource_name,
        read=lambda value: value,
        release_id=release,
        terminal=terminal,
    )
    return caller.run(caller.input(tuple(values), {}))


def _call_arguments(workload: WorkloadDefinition, arguments: Sequence[str]) -> list[object]:
    """The command line's arguments in the order the client contract declares them.

    Each is read as JSON, and as text where the parameter takes text or it is
    not JSON.
    """
    contract = workload.client_contract()
    if contract is None:
        return [parse_json_argument(raw) for raw in arguments]
    schemas = _positional_schemas(contract, len(arguments))
    name = workload.resource_name
    if len(arguments) > len(schemas):
        raise InvalidInputError(f"{name} takes {len(schemas)} arguments, not {len(arguments)}")
    positional = {ParameterKind.either, ParameterKind.positional}
    accepted = [item for item in contract.parameters if item.kind in positional]
    missing = [item.name for item in accepted[len(arguments) :] if item.required]
    if missing:
        raise InvalidInputError(f"{name} needs an argument for {', '.join(missing)}")
    keywords = [
        item.name
        for item in contract.parameters
        if item.kind is ParameterKind.keyword and item.required
    ]
    if keywords:
        raise InvalidInputError(
            f"{name} takes {', '.join(keywords)} by name only, which `lazycloud run` cannot give"
        )
    values: list[object] = []
    for raw, schema in zip(arguments, schemas, strict=False):
        value = parse_json_argument(raw)
        takes_text = schema.get("type") == "string"
        values.append(raw if takes_text and not isinstance(value, str) else value)
    return values


def _positional_schemas(contract: ClientContract, count: int) -> list[dict[str, Any]]:
    """The schema of each positional parameter, a repeating one up to `count` arguments."""
    schemas: list[dict[str, Any]] = []
    for parameter in contract.parameters:
        if parameter.kind in {ParameterKind.either, ParameterKind.positional}:
            schemas.append(parameter.json_schema)
        elif parameter.kind is ParameterKind.rest_positional:
            schemas += [parameter.json_schema] * (count - len(schemas))
    return schemas


def prepare(
    ctx: typer.Context,
    handler: Annotated[str, typer.Argument(help="One workload, such as module:object or .:name.")],
    workspace: WorkspaceOption = None,
) -> None:
    terminal = command_terminal()
    with control_workspace_scope(workspace or ""):
        workload = load_program(handler, terminal=terminal).only("prepare")
        client, selected = api_session(workspace=workspace, timeout_seconds=60)
        release = prepare_release(workload, client=client, workspace=selected, terminal=terminal)
    emit(ctx, payload={"release_id": str(release.id)}, view=str(release.id))


def shell(
    ctx: typer.Context,
    handler: Annotated[str | None, typer.Argument()] = None,
    container_id: Annotated[str | None, typer.Option("--container-id")] = None,
    sync_dir: Annotated[str | None, typer.Option("--sync-dir", "--sync")] = None,
    workspace: WorkspaceOption = None,
) -> None:
    _require_interactive_output(ctx)
    if handler is None:
        if container_id is None:
            raise typer.BadParameter("handler or --container-id is required")
        open_existing_shell(
            ctx,
            container_id=container_id,
            sync_dir=sync_dir,
            workspace=workspace,
        )
        return
    terminal = command_terminal()
    with control_workspace_scope(workspace or ""):
        workload = load_program(handler, terminal=terminal).only("shell")
        open_workload_shell(
            ctx, workload, sync_dir=sync_dir, workspace=workspace, terminal=terminal
        )


def open_workload_shell(
    ctx: typer.Context,
    workload: WorkloadDefinition,
    *,
    sync_dir: str | None,
    workspace: str | None,
    terminal: Terminal,
) -> None:
    """Open a shell in a new container of the workload's working-tree release."""
    _require_interactive_output(ctx)
    client = workloads(workspace=workspace, timeout_seconds=60)
    release = prepare_release(
        workload, client=client.api, workspace=client.workspace, terminal=terminal
    )
    session = Shell(client=client).create_standalone(str(release.id), sync_dir=sync_dir)
    _connect_shell(session, workload.resource_name, workspace=workspace)


def open_existing_shell(
    ctx: typer.Context,
    *,
    container_id: str,
    sync_dir: str | None = None,
    workspace: str | None = None,
) -> None:
    _require_interactive_output(ctx)
    indicator = ConnectingIndicator(short_id(container_id, 12)).start()
    try:
        shell_client = Shell(
            workspace=current_workspace(workspace),
            interactive_shell=InteractiveShell(on_attached=indicator.connected),
        )
        session = shell_client.create_existing(container_id, sync_dir=sync_dir)
        status = shell_client.connect(session)
    finally:
        indicator.connected()
    _exit_with_shell_status(status)


def _connect_shell(session: ShellSession, label: str, *, workspace: str | None) -> None:
    indicator = ConnectingIndicator(label).start()
    try:
        shell_client = Shell(
            workspace=current_workspace(workspace),
            interactive_shell=InteractiveShell(on_attached=indicator.connected),
        )
        status = shell_client.connect(session)
    finally:
        indicator.connected()
    _exit_with_shell_status(status)


def _require_interactive_output(ctx: typer.Context) -> None:
    if json_output_enabled(ctx):
        raise typer.BadParameter("--json cannot be used with an interactive shell")


def _exit_with_shell_status(exit_code: int) -> None:
    if exit_code:
        raise typer.Exit(exit_code)
