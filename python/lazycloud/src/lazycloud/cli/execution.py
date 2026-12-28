from __future__ import annotations

from collections.abc import Callable, Sequence
from dataclasses import replace
from functools import partial
from typing import Annotated, Any

import typer
from pydantic import JsonValue
from rich.console import RenderableType

from lazycloud._shared.arguments import read_written
from lazycloud._shared.deployments import DeploymentKind
from lazycloud._shared.errors import InvalidInputError
from lazycloud._terminal.cards import result_card
from lazycloud._terminal.formatting import short_id
from lazycloud.abstractions.pod import Pod
from lazycloud.abstractions.shell import shell_of_container, shell_of_release
from lazycloud.cli.components.completion import complete_references
from lazycloud.cli.components.ids import parse_id
from lazycloud.cli.components.options import (
    OptionalReferenceArgument,
    ReferenceArgument,
    ResultOutputOption,
    SyncDirOption,
    WorkspaceOption,
)
from lazycloud.cli.components.output import emit, refuse_json, table
from lazycloud.cli.components.progress import ConnectingIndicator, command_terminal
from lazycloud.cli.components.results import emit_result
from lazycloud.contracts.api import (
    ClientContract,
    CreateInstanceRequest,
    Deployment,
    DeploymentPlan,
    ParameterKind,
    PodKind,
    Release,
)
from lazycloud.control import (
    DEPLOY_TIMEOUT_SECONDS,
    api_session,
    control_workspace_scope,
    resolve_control_client_config,
    valid_request,
    workloads_client,
)
from lazycloud.exceptions import DeploymentRefusedError, ProgramError
from lazycloud.programs import AppFunctions, WorkloadDefinition, deployed_apps, load_program
from lazycloud.session.calls import FunctionCaller, called_release
from lazycloud.session.deployment import (
    deploy_functions,
    plan_app,
    prepare_release,
)
from lazycloud.terminal import Terminal
from lazycloud.terminal_shell import InteractiveShell

DEFAULT_PROGRAM = "app"
RUN_KINDS = frozenset({DeploymentKind.function, DeploymentKind.pod})


def deploy(
    ctx: typer.Context,
    references: Annotated[
        list[str] | None,
        typer.Argument(
            metavar="REFERENCE",
            help="Files that define apps, such as billing.app, or a workload in one, as app:name. "
            "The default is the file app.",
            show_default=False,
            autocompletion=complete_references,
        ),
    ] = None,
    prune: Annotated[
        bool,
        typer.Option("--prune", "-p", help="Delete deployed workloads the app no longer defines."),
    ] = False,
    plan: Annotated[
        bool, typer.Option("--plan", help="Show what a deploy would do, without deploying.")
    ] = False,
    workspace: WorkspaceOption = None,
    source_root: Annotated[
        str | None,
        typer.Option("--source-root", help="Directory to upload; the current one when left out."),
    ] = None,
) -> None:
    terminal = command_terminal()
    references = references or [DEFAULT_PROGRAM]
    with control_workspace_scope(workspace or ""):
        selected = [load_program(reference, terminal=terminal) for reference in references]
        single = next((item.workload for item in selected if item.workload is not None), None)
        if len(selected) > 1 and single is not None:
            raise typer.BadParameter("multiple references must select complete apps")
        if prune and single is not None:
            raise typer.BadParameter("--prune requires complete apps")
        targets = deployed_apps(
            (
                _in_workspace(app, workspace or app.workspace)
                for item in selected
                for app in item.definitions()
            ),
            prune=prune,
        )
        if not targets:
            raise ProgramError(f"{', '.join(references)} defines no app")
        client, selected_workspace = api_session(
            _only_workspace(targets), timeout_seconds=DEPLOY_TIMEOUT_SECONDS
        )
        if plan:
            _emit_plans(
                ctx,
                [
                    plan_app(
                        target,
                        client=client,
                        workspace=selected_workspace,
                        source_root=source_root,
                    )
                    for target in targets
                ],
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
        view = _app_deployments(targets, deployments)
    else:
        (deployment,) = deployments
        release = next(item for item in deployment.releases if item.name == single.resource_name)
        view = result_card(
            _release_summary(deployment.app.name, release),
            title="Workload deployed",
            tone="success",
        )
    emit(ctx, payload=_by_app(deployments), view=view)


def _in_workspace(app: AppFunctions, workspace: str | None) -> AppFunctions:
    return replace(app, workspace=resolve_control_client_config(workspace=workspace).workspace)


def _only_workspace(targets: Sequence[AppFunctions]) -> str | None:
    workspaces = {target.workspace for target in targets}
    if len(workspaces) > 1:
        named = ", ".join(f"{target.app} in {target.workspace}" for target in targets)
        raise ProgramError(
            f"one deploy goes to one workspace, and these apps are in several: {named}",
            hint="Deploy them one at a time, or pass --workspace to put them all in one.",
        )
    return workspaces.pop()


def _by_app(items: Sequence[Deployment] | Sequence[DeploymentPlan]) -> dict[str, JsonValue]:
    return {"apps": [item.model_dump(mode="json") for item in items]}


def _release_summary(app: str, release: Release) -> dict[str, JsonValue]:
    summary: dict[str, JsonValue] = {"name": release.name, "app": app}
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


def _emit_plans(ctx: typer.Context, plans: list[DeploymentPlan]) -> None:
    emit(
        ctx,
        payload=_by_app(plans),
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


def _app_deployments(
    targets: Sequence[AppFunctions], deployments: Sequence[Deployment]
) -> RenderableType:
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
    return result_card(
        summaries[0] if len(summaries) == 1 else summaries,
        title="App deployed" if len(summaries) == 1 else "Apps deployed",
        tone="success",
    )


def run(
    ctx: typer.Context,
    reference: ReferenceArgument,
    args: Annotated[
        list[str] | None,
        typer.Argument(
            metavar="ARGS", help="Arguments of the function, or the command a pod runs."
        ),
    ] = None,
    workspace: WorkspaceOption = None,
    output: ResultOutputOption = None,
) -> None:
    arguments = args or []
    terminal = command_terminal()
    with control_workspace_scope(workspace or ""):
        workload = load_program(reference, terminal=terminal).only("run", RUN_KINDS)
        execute = _start_pod if workload.kind is DeploymentKind.pod else _call_function
        result = execute(
            workload, arguments, workspace=workspace or workload.workspace, terminal=terminal
        )
    emit_result(ctx, result, output=output)


def _start_pod(
    workload: WorkloadDefinition, command: list[str], *, workspace: str | None, terminal: Terminal
) -> JsonValue:
    client = workloads_client(workspace, timeout_seconds=DEPLOY_TIMEOUT_SECONDS)
    release = prepare_release(
        workload, client=client.api, workspace=client.workspace, terminal=terminal
    )
    instance = client.create_instance(
        valid_request(
            CreateInstanceRequest.model_validate,
            {"release_id": release.id, **({"command": command} if command else {})},
        )
    )
    return instance.model_dump(mode="json")


def _call_function(
    workload: WorkloadDefinition,
    arguments: list[str],
    *,
    workspace: str | None,
    terminal: Terminal,
) -> JsonValue:
    values = _call_arguments(workload, arguments)
    client, selected = api_session(workspace, timeout_seconds=DEPLOY_TIMEOUT_SECONDS)
    release = called_release(
        workload,
        client=client,
        workspace=selected,
        prepare=lambda: (
            prepare_release(workload, client=client, workspace=selected, terminal=terminal).id
        ),
    )
    caller = FunctionCaller[JsonValue](
        client,
        selected,
        workload.app,
        workload.resource_name,
        release_id=release,
        terminal=terminal,
    )
    return caller.run(caller.input(tuple(values), {}))


def _call_arguments(workload: WorkloadDefinition, arguments: Sequence[str]) -> list[object]:
    contract = workload.client_contract()
    if contract is None:
        return [read_written({}, raw) for raw in arguments]
    schemas = _positional_schemas(contract, len(arguments))
    name = workload.resource_name
    if len(arguments) > len(schemas):
        plural = "" if len(schemas) == 1 else "s"
        raise InvalidInputError(
            f"{name} takes {len(schemas)} argument{plural}, not {len(arguments)}"
        )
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
    return [read_written(schema, raw) for raw, schema in zip(arguments, schemas, strict=False)]


def _positional_schemas(contract: ClientContract, count: int) -> list[dict[str, Any]]:
    schemas: list[dict[str, Any]] = []
    for parameter in contract.parameters:
        if parameter.kind in {ParameterKind.either, ParameterKind.positional}:
            schemas.append(parameter.json_schema)
        elif parameter.kind is ParameterKind.rest_positional:
            schemas += [parameter.json_schema] * (count - len(schemas))
    return schemas


def prepare(
    ctx: typer.Context,
    reference: ReferenceArgument,
    workspace: WorkspaceOption = None,
) -> None:
    terminal = command_terminal()
    with control_workspace_scope(workspace or ""):
        workload = load_program(reference, terminal=terminal).only("prepare")
        client, selected = api_session(
            workspace or workload.workspace, timeout_seconds=DEPLOY_TIMEOUT_SECONDS
        )
        release = prepare_release(workload, client=client, workspace=selected, terminal=terminal)
    emit(ctx, payload={"release_id": release.id}, view=release.id)


def shell(
    ctx: typer.Context,
    reference: OptionalReferenceArgument = None,
    container_id: Annotated[
        str | None, typer.Option("--container-id", help="Open it in this running container.")
    ] = None,
    sync_dir: SyncDirOption = None,
    workspace: WorkspaceOption = None,
) -> None:
    refuse_json(ctx, "an interactive shell")
    if container_id is not None:
        if reference is not None:
            raise typer.BadParameter("give REFERENCE or --container-id, not both")
        container = parse_id(container_id, "--container-id")
        client = workloads_client(workspace)
        _open_shell(
            short_id(container_id, 12),
            partial(shell_of_container, client, container, sync_dir=sync_dir),
        )
        return
    terminal = command_terminal()
    with control_workspace_scope(workspace or ""):
        workload = (
            Pod(_app="dev", name="dev")._definition
            if reference is None
            else load_program(reference, terminal=terminal).only("shell")
        )
        client = workloads_client(
            workspace or workload.workspace, timeout_seconds=DEPLOY_TIMEOUT_SECONDS
        )
        release = prepare_release(
            workload, client=client.api, workspace=client.workspace, terminal=terminal
        )
        _open_shell(
            workload.resource_name, partial(shell_of_release, client, release.id, sync_dir=sync_dir)
        )


def _open_shell(target: str, opened: Callable[..., int]) -> None:
    indicator = ConnectingIndicator(target).start()
    try:
        status = opened(interactive=InteractiveShell(on_attached=indicator.connected))
    finally:
        indicator.connected()
    if status:
        raise typer.Exit(status)
