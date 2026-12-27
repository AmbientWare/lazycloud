from __future__ import annotations

import subprocess
import sys
import time
import webbrowser
from itertools import islice
from typing import Annotated, Any

import typer
from pydantic import JsonValue
from rich.text import Text

from lazycloud._shared.serialization import to_json_value
from lazycloud._shared.timestamps import utc_now
from lazycloud._terminal.cards import notice_card, result_card
from lazycloud._terminal.formatting import duration
from lazycloud._terminal.streams import console
from lazycloud._terminal.theme import state_style, styled
from lazycloud.abstractions.pod import PodOperationError, attach_container
from lazycloud.cli.components.ids import parse_id
from lazycloud.cli.components.options import WorkspaceOption, YesOption
from lazycloud.cli.components.output import (
    emit,
    json_output_enabled,
    print_payload,
    table,
    write_stream,
)
from lazycloud.cli.components.prompts import confirm_destructive
from lazycloud.cli.control import api_session
from lazycloud.cli.machine_join import agent_join_interrupted, build_machine_join_command
from lazycloud.clients.api import pages
from lazycloud.clients.compute import ComputeApi
from lazycloud.contracts.api import (
    AwsConnection,
    AwsConnectionAction,
    AwsConnectionAuthorization,
    AwsConnectionPhase,
    AwsConnectionRequest,
    AwsReconnectRequest,
    ComputeInstancePage,
    ComputeWorkloadPage,
    Machine,
    MachineJoinRequest,
    MachineLifecycle,
    MachineUpdate,
    StopReason,
)
from lazycloud.control import (
    api_client,
    resolve_control_client_config,
    workloads_client,
)
from lazycloud.terminal import Terminal

container_app = typer.Typer(help="Inspect and manage containers.")
machine_app = typer.Typer(help="Manage self-hosted machines.")
cloud_app = typer.Typer(help="Connect and manage this account's cloud connection.")
cloud_connect_app = typer.Typer(help="Connect a cloud provider account.")
cloud_app.add_typer(cloud_connect_app, name="connect")
compute_app = typer.Typer(help="Inspect workspace compute capacity.")


def _compute(workspace: str | None = None) -> ComputeApi:
    return ComputeApi(api_client(resolve_control_client_config(workspace=workspace)))


@compute_app.command("status", help="Show workspace compute capacity.")
def compute_status(
    ctx: typer.Context,
    workspace: WorkspaceOption = None,
) -> None:
    client, selected = api_session(workspace=workspace)
    response = ComputeApi(client).summary(selected)
    if json_output_enabled(ctx):
        print_payload(ctx, response.model_dump(mode="json"))
        return
    connection = response.connection
    instance_states = [f"{response.instances.ready} ready"]
    if response.instances.pending:
        instance_states.append(f"{response.instances.pending} pending")
    if response.instances.degraded:
        instance_states.append(f"{response.instances.degraded} degraded")
    console.print(
        result_card(
            {
                "cloud": connection.account_id if connection is not None else "not connected",
                "instances": ", ".join(instance_states),
                "workloads": response.workload_count,
            },
        )
    )


@compute_app.command("instances", help="List the connected cloud account's instances.")
def compute_instances(
    ctx: typer.Context,
    workspace: WorkspaceOption = None,
) -> None:
    instances = _compute(workspace).instances()
    if json_output_enabled(ctx):
        print_payload(ctx, ComputeInstancePage(instances=instances).model_dump(mode="json"))
        return
    rows = [
        [
            item.provider,
            item.region,
            item.instance_type,
            item.lifecycle.value,
            item.lifecycle_failure.value if item.lifecycle_failure is not None else "",
            item.lifecycle_message,
        ]
        for item in instances
    ]
    console.print(
        table(
            "Compute instances",
            ["provider", "region", "type", "lifecycle", "failure", "detail"],
            rows,
        )
    )


@compute_app.command("workloads", help="List workloads and the machine each is pinned to.")
def compute_workloads(
    ctx: typer.Context,
    workspace: WorkspaceOption = None,
) -> None:
    client, selected = api_session(workspace=workspace)
    workloads = ComputeApi(client).workloads(selected)
    rows = [[item.name, item.kind.value, item.machine] for item in workloads]
    emit(
        ctx,
        payload=ComputeWorkloadPage(workloads=workloads).model_dump(mode="json"),
        view=table("Compute workloads", ["name", "kind", "machine"], rows),
    )


@cloud_connect_app.command("aws")
def cloud_connect_aws(
    ctx: typer.Context,
    account_id: Annotated[str, typer.Option("--account-id", help="AWS account ID.")],
    role_arn: Annotated[
        str | None,
        typer.Option("--role-arn", help="Existing cross-account management role."),
    ] = None,
) -> None:
    """Connect an AWS account for workspaces you create with `--cloud aws`."""
    fields: dict[str, object] = {"account_id": account_id}
    if role_arn is not None:
        fields["role_arn"] = role_arn
    response = _compute().connect_aws(AwsConnectionRequest.model_validate(fields))
    _emit_authorization(ctx, response, title="AWS authorization required")


@cloud_app.command("reconnect")
def cloud_reconnect(
    ctx: typer.Context,
    role_arn: Annotated[
        str | None,
        typer.Option("--role-arn", help="Connected enterprise role to revalidate."),
    ] = None,
) -> None:
    """Start replacement authorization for the connected account."""
    response = _compute().reconnect_aws(
        AwsReconnectRequest(role_arn=role_arn) if role_arn is not None else AwsReconnectRequest()
    )
    _emit_authorization(ctx, response, title="Replacement authorization required")


@cloud_app.command("authorize")
def cloud_authorize(
    ctx: typer.Context,
) -> None:
    """Open the pending connection stack in the AWS Console."""
    connection = _compute().aws_connection()
    if (
        connection is None
        or AwsConnectionAction.AwsAuthorize not in connection.available_actions
        or connection.customer_action is None
    ):
        raise RuntimeError("there is no pending AWS authorization to complete in the AWS Console")
    url = connection.customer_action.url
    emit(
        ctx,
        payload=connection.model_dump(mode="json"),
        view=result_card(
            {"account_id": connection.account_id},
            title="Create the connection stack in AWS",
            tone="info",
            message=_CREATE_STACK,
        ),
    )
    _show_console_link(ctx, url)


@cloud_app.command("validate")
def cloud_validate(
    ctx: typer.Context,
) -> None:
    """Validate the pending or active cloud authorization."""
    response = _compute().validate_aws()
    account_id = response.account_id
    failure = _aws_validation_failure(response)
    summary: dict[str, object] = {
        "account_id": account_id,
        "phase": response.phase.value,
    }
    if failure is not None:
        summary["issue"] = f"{failure[0]}: {failure[1]}"
    elif response.detail:
        summary["detail"] = response.detail
    emit(
        ctx,
        payload=response.model_dump(mode="json"),
        view=result_card(
            to_json_value(summary),
            title="AWS authorization validated" if failure is None else "AWS validation failed",
            tone="success" if failure is None else "warning",
        ),
    )
    if failure is not None:
        raise typer.Exit(code=1)


@cloud_app.command("status")
def cloud_status(
    ctx: typer.Context,
    watch: Annotated[bool, typer.Option("--watch", help="Wait for a connection phase.")] = False,
    until: Annotated[
        AwsConnectionPhase | None,
        typer.Option("--until", help="Connection phase to wait for."),
    ] = None,
    interval_seconds: Annotated[float, typer.Option("--interval", min=0.2)] = 2.0,
    timeout_seconds: Annotated[float, typer.Option("--timeout", min=1.0)] = 600.0,
) -> None:
    """Show the workspace's cloud connection status."""
    if until is not None and not watch:
        raise typer.BadParameter("--until requires --watch")
    if watch and until is None:
        raise typer.BadParameter("--watch requires --until")
    compute = _compute()
    response = compute.aws_connection()
    if response is None:
        emit(
            ctx,
            payload={"connection": None},
            view=notice_card(
                "No cloud account is connected.",
                tone="neutral",
            ),
        )
        return
    account_id = response.account_id
    if watch:
        target_phase = until
        if target_phase is None:
            raise typer.BadParameter("--watch requires --until")
        deadline = time.monotonic() + timeout_seconds
        while response.phase is not target_phase:
            _print_cloud_poll(account_id, response, started_at=deadline - timeout_seconds)
            if time.monotonic() >= deadline:
                raise RuntimeError(
                    f"timed out waiting for AWS account {account_id} to reach {target_phase.value}"
                )
            time.sleep(interval_seconds)
            current = compute.aws_connection()
            if current is None:
                raise RuntimeError("the AWS account connection was removed while waiting")
            response = current
    emit(
        ctx,
        payload=response.model_dump(mode="json"),
        view=result_card(to_json_value(_connection_summary(response))),
    )


@cloud_app.command("disconnect")
def cloud_disconnect(
    ctx: typer.Context,
    open_console: Annotated[
        bool,
        typer.Option(
            "--open/--no-open",
            help="Open the AWS Console when removal needs your action.",
        ),
    ] = False,
    wait: Annotated[
        bool,
        typer.Option(
            "--wait/--no-wait",
            help="Wait until the connection is removed or needs your action.",
        ),
    ] = False,
    interval_seconds: Annotated[float, typer.Option("--interval", min=0.2)] = 5.0,
    timeout_seconds: Annotated[float, typer.Option("--timeout", min=1.0)] = 7200.0,
    yes: YesOption = False,
) -> None:
    """Disconnect the cloud account and remove its managed compute."""
    confirm_destructive(
        ctx,
        subject="cloud disconnect",
        consequence="Work running in the account stops and its managed compute is removed.",
        yes=yes,
    )
    compute = _compute()
    current = compute.aws_connection()
    if current is None:
        raise RuntimeError("this workspace does not have an AWS account connection")
    account_id = current.account_id
    connection = compute.disconnect_aws()
    if wait and connection is not None:
        deadline = time.monotonic() + timeout_seconds
        while connection is not None and connection.phase is not AwsConnectionPhase.action_required:
            _print_cloud_poll(account_id, connection, started_at=deadline - timeout_seconds)
            if time.monotonic() >= deadline:
                raise RuntimeError(f"timed out waiting for AWS account {account_id} removal")
            time.sleep(interval_seconds)
            connection = compute.aws_connection()
    payload: dict[str, object] = {
        "connection": connection.model_dump(mode="json") if connection is not None else None
    }
    if connection is None:
        emit(
            ctx,
            payload=payload,
            view=result_card(
                {"account_id": account_id, "status": "removed"},
                title="AWS account removed",
                tone="success",
            ),
        )
        return
    if connection.phase is not AwsConnectionPhase.action_required:
        emit(
            ctx,
            payload=payload,
            view=result_card(
                to_json_value(_connection_summary(connection)),
                title="AWS disconnect started",
                tone="info",
                message="`lazycloud cloud disconnect --wait` waits for the outcome.",
            ),
        )
        return
    emit(
        ctx,
        payload=payload,
        view=result_card(
            to_json_value(_connection_summary(connection)),
            title="AWS disconnect needs your action",
            tone="warning",
            message=(
                "LazyCloud keeps retrying and finishes once the cause is fixed; "
                "`lazycloud cloud retry` tries again at once.\n"
                "`lazycloud cloud forget` removes the connection and lists what stays in AWS."
            ),
        ),
    )
    if open_console and connection.customer_action is not None:
        webbrowser.open(connection.customer_action.url)
    raise typer.Exit(code=1)


@cloud_app.command("forget")
def cloud_forget(
    ctx: typer.Context,
    yes: YesOption = False,
) -> None:
    """Remove a connection whose disconnect cannot finish, and list what stays in AWS."""
    confirm_destructive(
        ctx,
        subject="cloud forget",
        consequence=(
            "LazyCloud stops managing this AWS account. Anything it could not delete "
            "stays in AWS for you to remove."
        ),
        yes=yes,
    )
    result = _compute().forget_aws()
    rows = [
        [item.kind.value, item.id, item.region, item.console_url] for item in result.left_in_aws
    ]
    emit(
        ctx,
        payload=result.model_dump(mode="json"),
        view=table(
            "Left in AWS",
            ["kind", "id", "region", "aws console"],
            rows,
            title="AWS connection forgotten. These stay in AWS for you to delete:",
        )
        if rows
        else notice_card(
            "Nothing was left in AWS.", title="AWS connection forgotten", tone="success"
        ),
    )


@cloud_app.command("cancel-reconnect")
def cloud_cancel_reconnect(
    ctx: typer.Context,
) -> None:
    """Cancel a pending replacement authorization."""
    response = _compute().cancel_aws_reconnect()
    emit(
        ctx,
        payload=response.model_dump(mode="json"),
        view=result_card(
            to_json_value(_connection_summary(response)),
            title="Reconnect cancelled",
            tone="success",
        ),
    )


@cloud_app.command("retry")
def cloud_retry(
    ctx: typer.Context,
) -> None:
    """Retry the connection's current pending action."""
    response = _compute().retry_aws()
    emit(
        ctx,
        payload=response.model_dump(mode="json"),
        view=result_card(
            to_json_value(_connection_summary(response)),
            title="Cloud action retried",
            tone="info",
        ),
    )


_CREATE_STACK = (
    "The link below opens the stack in the AWS Console. Review it, tick the IAM "
    "acknowledgement and choose Create stack. LazyCloud checks the connection once the "
    "stack finishes; `lazycloud cloud status --watch --until ready` follows it."
)


def _emit_authorization(
    ctx: typer.Context, response: AwsConnectionAuthorization, *, title: str
) -> None:
    summary: dict[str, JsonValue] = {
        "account_id": response.connection.account_id,
        "phase": response.connection.phase.value,
    }
    message = ""
    console_url = response.authorization.console_url
    if console_url is not None:
        message = _CREATE_STACK
    if response.authorization.external_id is not None:
        summary["external_id"] = response.authorization.external_id
        message = "Run `lazycloud cloud validate` once the role requires this external ID."
    emit(
        ctx,
        payload=response.model_dump(mode="json"),
        view=result_card(summary, title=title, tone="info", message=message),
    )
    if console_url is not None:
        _show_console_link(ctx, console_url)


def _show_console_link(ctx: typer.Context, url: str) -> None:
    if json_output_enabled(ctx):
        return
    console.print(Text(url), soft_wrap=True)
    webbrowser.open(url)


def _aws_validation_failure(response: AwsConnection) -> tuple[str, str] | None:
    for authorization in (response.pending_authorization, response.active_authorization):
        if authorization is not None and authorization.error_code is not None:
            return authorization.error_code.value, authorization.error_message or response.detail
    return None


def _connection_summary(response: AwsConnection) -> dict[str, object]:
    summary: dict[str, object] = {
        "account_id": response.account_id,
        "phase": response.phase.value,
    }
    if response.detail:
        summary["detail"] = response.detail
    if response.customer_action is not None:
        summary["action"] = response.customer_action.label
        summary["action_url"] = response.customer_action.url
    return summary


def _print_cloud_poll(
    account_id: str,
    response: AwsConnection,
    *,
    started_at: float,
) -> None:
    elapsed = duration(time.monotonic() - started_at)
    status = styled(response.phase.value.replace("_", " "), state_style(response.phase))
    console.print(f"[{elapsed}] {account_id}", status, response.detail, soft_wrap=True)


@container_app.command("list", help="List recent containers.")
def container_list(
    ctx: typer.Context,
    limit: Annotated[int, typer.Option("--limit", min=1, max=1000)] = 100,
    workspace: WorkspaceOption = None,
) -> None:
    client, selected_workspace = api_session(workspace=workspace)
    found = (
        item
        for page in pages(
            lambda cursor: client.list_containers(selected_workspace, limit=limit, cursor=cursor)
        )
        for item in page.containers
    )
    containers = list(islice(found, limit))
    rows: list[list[Any]] = [
        [
            item.function,
            item.state.value,
            item.stop_reason.value if item.stop_reason is not None else None,
            str(item.id),
        ]
        for item in containers
    ]
    emit(
        ctx,
        payload=[item.model_dump(mode="json") for item in containers],
        view=table("Containers", ["name", "status", "exit", "id"], rows),
    )


@container_app.command("attach", help="Attach to a container's output until it exits.")
def container_attach(
    ctx: typer.Context,
    container_id: str,
    workspace: WorkspaceOption = None,
) -> None:
    client = workloads_client(resolve_control_client_config(workspace=workspace))
    json_output = json_output_enabled(ctx)
    try:
        attached = attach_container(
            client,
            parse_id(container_id, "CONTAINER_ID"),
            write=None if json_output else write_stream,
            terminal=Terminal(quiet=json_output),
        )
    except PodOperationError as exc:
        raise typer.BadParameter(str(exc)) from exc
    finished = client.api.get_container(client.workspace, parse_id(container_id, "CONTAINER_ID"))
    payload: dict[str, object] = {**finished.model_dump(mode="json"), "output": attached.output}
    if attached.exit_code is not None:
        emit(
            ctx,
            payload=payload,
            view=result_card(
                {"exit_code": attached.exit_code},
                title="Container finished",
                tone="success" if attached.exit_code == 0 else "warning",
            ),
        )
        if attached.exit_code != 0:
            raise typer.Exit(attached.exit_code)
        return
    reason = attached.stop_reason
    emit(
        ctx,
        payload=payload,
        view=result_card(
            {"exit": reason.value if reason is not None else "Not reported"},
            title="Container finished",
            tone="success" if reason is StopReason.stopped else "warning",
        ),
    )
    if reason is not StopReason.stopped:
        raise typer.Exit(1)


@container_app.command("checkpoint", help="Create a container checkpoint.")
def container_checkpoint(
    ctx: typer.Context,
    container_id: str,
    checkpoint_id: Annotated[str | None, typer.Option("--checkpoint-id")] = None,
    workspace: WorkspaceOption = None,
) -> None:
    client = workloads_client(resolve_control_client_config(workspace=workspace))
    snapshot_id = parse_id(checkpoint_id, "--checkpoint-id") if checkpoint_id else None
    response = client.snapshot(parse_id(container_id, "CONTAINER_ID"), snapshot_id=snapshot_id)
    emit(
        ctx,
        payload=response.model_dump(mode="json"),
        view=notice_card(f"Created checkpoint {response.id}.", tone="success"),
    )


@container_app.command("delete-checkpoint", help="Delete a container checkpoint.")
def container_delete_checkpoint(
    ctx: typer.Context,
    checkpoint_id: str,
    yes: YesOption = False,
    workspace: WorkspaceOption = None,
) -> None:
    confirm_destructive(
        ctx,
        subject=f"container delete-checkpoint `{checkpoint_id}`",
        consequence="Nothing can be restored from this checkpoint afterwards.",
        yes=yes,
    )
    client = workloads_client(resolve_control_client_config(workspace=workspace))
    client.delete_snapshot(parse_id(checkpoint_id, "CHECKPOINT_ID"))
    emit(
        ctx,
        payload={"checkpoint_id": checkpoint_id},
        view=notice_card(f"Deleted checkpoint {checkpoint_id}.", tone="success"),
    )


@container_app.command("stop", help="Stop one or more containers.")
def container_stop(
    ctx: typer.Context,
    container_ids: Annotated[list[str], typer.Argument()],
    workspace: WorkspaceOption = None,
) -> None:
    client, selected_workspace = api_session(workspace=workspace)
    results: list[dict[str, object]] = []
    for container_id in container_ids:
        client.stop_container(selected_workspace, parse_id(container_id, "CONTAINER_ID"))
        results.append({"container_id": container_id})
    emit(
        ctx,
        payload=results,
        view=notice_card(
            f"Stopped {len(results)} container{'s' if len(results) != 1 else ''}.",
            tone="success",
        ),
    )


@machine_app.command("list", help="List joined machines.")
def machine_list(
    ctx: typer.Context,
    workspace: WorkspaceOption = None,
) -> None:
    client, selected = api_session(workspace=workspace)
    machines = ComputeApi(client).machines(selected)
    rows: list[list[str]] = [
        [
            item.name,
            ", ".join(item.workspaces),
            _machine_phase(item),
            _machine_hardware(item),
            str(item.id),
        ]
        for item in machines
    ]
    emit(
        ctx,
        payload=[item.model_dump(mode="json") for item in machines],
        view=table("Machines", ["name", "workspaces", "lifecycle", "type", "id"], rows),
    )


def _machine_hardware(machine: Machine) -> str:
    architecture = machine.architecture.value if machine.architecture else ""
    return " ".join(part for part in (architecture, machine.gpu) if part)


def _machine_phase(machine: Machine) -> str:
    if machine.lifecycle is not MachineLifecycle.offline or machine.last_seen_at is None:
        return machine.lifecycle.value
    return f"offline {duration((utc_now() - machine.last_seen_at).total_seconds())}"


@machine_app.command("update", help="Change the workspaces a joined machine serves.")
def machine_update(
    ctx: typer.Context,
    machine: Annotated[str, typer.Argument(help="Machine name or ID.")],
    workspaces: Annotated[
        list[str],
        typer.Option(
            "--workspaces",
            help="Workspace names whose workloads may run on this machine, comma-separated.",
        ),
    ],
) -> None:
    names = _workspace_names(workspaces)
    if not names:
        raise typer.BadParameter("--workspaces needs at least one workspace name")
    response = _compute().update_machine(
        machine, MachineUpdate.model_validate({"workspaces": names})
    )
    emit(
        ctx,
        payload=response.model_dump(mode="json"),
        view=result_card({"name": response.name, "workspaces": ", ".join(response.workspaces)}),
    )


@machine_app.command("join", help="Join this machine to your account.")
def machine_join(
    ctx: typer.Context,
    name: Annotated[
        str,
        typer.Option("--name", help="Name workloads pin to; unique across the account."),
    ],
    workspaces: Annotated[
        list[str],
        typer.Option(
            "--workspaces",
            help="Workspace names whose workloads may run on this machine, comma-separated.",
        ),
    ],
    gpu: Annotated[
        list[str] | None,
        typer.Option("--gpu", help="GPU type this machine contributes."),
    ] = None,
    max_cpu: Annotated[
        str,
        typer.Option(
            "--max-cpu",
            help="Maximum CPUs to advertise, such as 2 or 1.5; one CPU is one physical core.",
        ),
    ] = "",
    max_memory: Annotated[
        str,
        typer.Option("--max-memory", help="Maximum memory to advertise, for example 32Gi."),
    ] = "",
    max_gpus: Annotated[
        int,
        typer.Option("--max-gpus", min=0, help="Maximum GPUs to advertise."),
    ] = 0,
    gpu_ids: Annotated[
        str,
        typer.Option("--gpu-ids", help="Comma-separated GPU device IDs to expose."),
    ] = "",
    background: Annotated[
        bool,
        typer.Option(
            "--background/--foreground",
            help="Install the agent as a service that keeps running, or run it in this terminal.",
        ),
    ] = True,
    service_manager: Annotated[
        str,
        typer.Option("--service-manager", help="Service manager for background installs."),
    ] = "",
    service_name: Annotated[
        str,
        typer.Option("--service-name", help="Background service name."),
    ] = "",
    state_dir: Annotated[
        str,
        typer.Option("--state-dir", help="Agent state directory."),
    ] = "",
) -> None:
    if gpu_ids and max_gpus:
        raise typer.BadParameter("--gpu-ids and --max-gpus cannot both be set")
    workspace_names = _workspace_names(workspaces)
    if not workspace_names:
        raise typer.BadParameter("--workspaces needs at least one workspace name")

    response = _compute().join_command(
        MachineJoinRequest.model_validate(
            {"name": name, "workspaces": workspace_names, "gpu": list(gpu or [])}
        )
    )
    command = build_machine_join_command(
        response.command,
        max_cpu=max_cpu,
        max_memory=max_memory,
        max_gpus=max_gpus,
        gpu_ids=gpu_ids,
        background=background,
        service_manager=service_manager,
        service_name=service_name,
        state_dir=state_dir,
    )
    try:
        exit_code = subprocess.call(
            command, shell=True, stdout=sys.stderr if json_output_enabled(ctx) else None
        )
    except KeyboardInterrupt:
        return
    if agent_join_interrupted(exit_code):
        return
    if exit_code:
        raise typer.Exit(exit_code)
    emit(
        ctx,
        payload={"status": "running"},
        view=notice_card("The agent is running.", title="Machine joined", tone="success"),
    )


@machine_app.command("remove", help="Remove a joined machine.")
def machine_remove(
    ctx: typer.Context,
    machine_id: str,
    yes: YesOption = False,
    workspace: WorkspaceOption = None,
) -> None:
    confirm_destructive(
        ctx,
        subject=f"machine remove `{machine_id}`",
        consequence="LazyCloud stops using this machine and the work running on it ends.",
        yes=yes,
    )
    _compute(workspace).remove_machine(machine_id)
    emit(
        ctx,
        payload={"machine_id": machine_id, "removed": True},
        view=notice_card(f"Removed {machine_id}.", tone="success"),
    )


def _workspace_names(values: list[str]) -> list[str]:
    names: list[str] = []
    for value in values:
        for name in value.split(","):
            name = name.strip()
            if name and name not in names:
                names.append(name)
    return names
