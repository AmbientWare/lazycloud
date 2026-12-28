from __future__ import annotations

import subprocess
import sys
import time
import webbrowser
from dataclasses import dataclass, field
from functools import partial
from typing import Annotated, Any

import typer
from pydantic import JsonValue
from rich.text import Text

from lazycloud._shared.ids import canonical_id
from lazycloud._shared.serialization import to_json_value
from lazycloud._shared.timestamps import utc_now
from lazycloud._terminal.cards import notice_card, result_card
from lazycloud._terminal.formatting import duration
from lazycloud._terminal.streams import console
from lazycloud._terminal.theme import state_style, styled
from lazycloud.abstractions.pod import attach_container
from lazycloud.cli.components.errors import ClientError
from lazycloud.cli.components.ids import parse_id
from lazycloud.cli.components.options import (
    DEFAULT_TAIL,
    FollowOption,
    LimitOption,
    TailOption,
    TimestampsOption,
    WorkspaceOption,
    YesOption,
    wait_option,
)
from lazycloud.cli.components.output import (
    emit,
    emit_deleted,
    emit_list,
    emit_rows,
    first_rows,
    json_output_enabled,
    print_payload,
    table,
    write_stream,
)
from lazycloud.cli.components.prompts import confirm_destructive
from lazycloud.cli.logs import print_logs
from lazycloud.cli.machine_join import agent_join_interrupted, build_machine_join_command
from lazycloud.clients.compute import ComputeApi
from lazycloud.contracts.api import (
    AwsConnection,
    AwsConnectionAction,
    AwsConnectionAuthorization,
    AwsConnectionPhase,
    AwsConnectionRequest,
    AwsReconnectRequest,
    Machine,
    MachineJoinRequest,
    MachineLifecycle,
    MachineUpdate,
    StopReason,
)
from lazycloud.control import (
    api_client,
    api_session,
    resolve_control_client_config,
    valid_request,
    workloads_client,
)
from lazycloud.session.saving import save_snapshot
from lazycloud.terminal import Terminal

container_app = typer.Typer(help="Inspect and manage containers.")
snapshot_app = typer.Typer(help="Keep a container's memory and disk as a snapshot.")
container_app.add_typer(snapshot_app, name="snapshot")
machine_app = typer.Typer(help="Manage your own machines.")
cloud_app = typer.Typer(help="Connect and manage this account's cloud connection.")
cloud_connect_app = typer.Typer(help="Connect a cloud provider account.")
cloud_app.add_typer(cloud_connect_app, name="connect")
compute_app = typer.Typer(help="Inspect compute capacity.")

ContainerIdArgument = Annotated[
    str, typer.Argument(metavar="CONTAINER_ID", help="ID of the container.")
]
MachineArgument = Annotated[str, typer.Argument(metavar="MACHINE", help="Machine name or ID.")]
ServesOption = Annotated[
    list[str],
    typer.Option(
        "--workspace",
        help="A workspace this machine serves, whose workloads may run on it; repeat for several.",
    ),
]
PollIntervalOption = Annotated[
    float | None, typer.Option("--interval", min=0.2, help="Seconds between checks.")
]
PollTimeoutOption = Annotated[
    float | None, typer.Option("--timeout", min=1.0, help="Seconds to wait at most.")
]


def _account() -> ComputeApi:
    return ComputeApi(api_client(resolve_control_client_config()))


@compute_app.command("status", help="Show workspace compute capacity.")
def compute_status(
    ctx: typer.Context,
    workspace: WorkspaceOption = None,
) -> None:
    client, selected = api_session(workspace)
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
def compute_instances(ctx: typer.Context) -> None:
    instances = _account().instances()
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
    columns = ["provider", "region", "type", "status", "failure", "detail"]
    emit_list(ctx, instances, table("Compute instances", columns, rows))


@compute_app.command("workloads", help="List workloads and the machine each is pinned to.")
def compute_workloads(
    ctx: typer.Context,
    workspace: WorkspaceOption = None,
) -> None:
    client, selected = api_session(workspace)
    workloads = ComputeApi(client).workloads(selected)
    rows = [[item.name, item.kind.value, item.machine] for item in workloads]
    emit_list(ctx, workloads, table("Compute workloads", ["name", "kind", "machine"], rows))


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
    response = _account().connect_aws(valid_request(AwsConnectionRequest.model_validate, fields))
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
    response = _account().reconnect_aws(
        valid_request(AwsReconnectRequest, role_arn=role_arn)
        if role_arn is not None
        else AwsReconnectRequest()
    )
    _emit_authorization(ctx, response, title="Replacement authorization required")


@cloud_app.command("authorize")
def cloud_authorize(
    ctx: typer.Context,
) -> None:
    """Open the pending connection stack in the AWS Console."""
    connection = _account().aws_connection()
    if (
        connection is None
        or AwsConnectionAction.authorize not in connection.available_actions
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
    response = _account().validate_aws()
    account_id = response.account_id
    failure = _aws_validation_failure(response)
    summary: dict[str, object] = {
        "account_id": account_id,
        "status": response.phase.value,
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
    until: Annotated[
        AwsConnectionPhase | None,
        typer.Option("--until", help="Wait until the connection reaches this status."),
    ] = None,
    interval: PollIntervalOption = None,
    timeout: PollTimeoutOption = None,
) -> None:
    """Show the account's cloud connection."""
    if until is None and (interval is not None or timeout is not None):
        raise typer.BadParameter("--interval and --timeout need --until")
    compute = _account()
    response = compute.aws_connection()
    if response is None:
        if until is not None:
            raise ClientError(
                f"no cloud account is connected, so none can reach {until.value}",
                type="not_connected",
                title="No cloud account",
                hint="Connect one with `lazycloud cloud connect aws`.",
            )
        emit(
            ctx,
            payload={"connection": None},
            view=notice_card(
                "No cloud account is connected.",
                tone="neutral",
            ),
        )
        return
    if until is not None:
        account_id = response.account_id
        poll = _Poll(account_id, interval or 2.0, timeout or 600.0)
        while response.phase is not until:
            poll.wait(response, f"to reach {until.value}")
            current = compute.aws_connection()
            if current is None:
                raise RuntimeError("the AWS account was disconnected while waiting")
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
        bool, wait_option(help="Wait until the account is disconnected or needs your action.")
    ] = False,
    interval: PollIntervalOption = None,
    timeout: PollTimeoutOption = None,
    yes: YesOption = False,
) -> None:
    """Disconnect the cloud account and remove its managed compute."""
    if not wait and (interval is not None or timeout is not None):
        raise typer.BadParameter("--interval and --timeout need --wait")
    confirm_destructive(
        ctx,
        subject="cloud disconnect",
        consequence="Work running in the account stops and its managed compute is removed.",
        yes=yes,
    )
    compute = _account()
    current = compute.aws_connection()
    if current is None:
        raise RuntimeError("no AWS account is connected")
    account_id = current.account_id
    connection = compute.disconnect_aws()
    if wait:
        poll = _Poll(account_id, interval or 5.0, timeout or 7200.0)
        while connection is not None and connection.phase is not AwsConnectionPhase.action_required:
            poll.wait(connection, "to be disconnected")
            connection = compute.aws_connection()
    payload: dict[str, object] = {
        "connection": connection.model_dump(mode="json") if connection is not None else None
    }
    if connection is None:
        emit(
            ctx,
            payload=payload,
            view=result_card(
                {"account_id": account_id, "status": "disconnected"},
                title="AWS account disconnected",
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
    result = _account().forget_aws()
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
    response = _account().cancel_aws_reconnect()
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
    response = _account().retry_aws()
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
    "stack finishes; `lazycloud cloud status --until ready` follows it."
)


def _emit_authorization(
    ctx: typer.Context, response: AwsConnectionAuthorization, *, title: str
) -> None:
    summary: dict[str, JsonValue] = {
        "account_id": response.connection.account_id,
        "status": response.connection.phase.value,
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
        "status": response.phase.value,
    }
    if response.detail:
        summary["detail"] = response.detail
    if response.customer_action is not None:
        summary["action"] = response.customer_action.label
        summary["action_url"] = response.customer_action.url
    return summary


@dataclass(slots=True)
class _Poll:
    account_id: str
    interval: float
    timeout: float
    started: float = field(default_factory=time.monotonic)

    def wait(self, connection: AwsConnection, outcome: str) -> None:
        elapsed = time.monotonic() - self.started
        status = styled(connection.phase.value.replace("_", " "), state_style(connection.phase))
        line = f"[{duration(elapsed)}] {self.account_id}"
        console.print(line, status, connection.detail, soft_wrap=True)
        if elapsed >= self.timeout:
            raise RuntimeError(f"timed out waiting for AWS account {self.account_id} {outcome}")
        time.sleep(self.interval)


@container_app.command("list", help="List recent containers.")
def container_list(
    ctx: typer.Context,
    limit: LimitOption = 100,
    workspace: WorkspaceOption = None,
) -> None:
    client, selected_workspace = api_session(workspace)
    containers = first_rows(
        lambda cursor, size: client.list_containers(selected_workspace, limit=size, cursor=cursor),
        lambda page: page.containers,
        limit,
    )
    rows: list[list[Any]] = [
        [
            item.name,
            item.state.value,
            item.stop_reason.value if item.stop_reason is not None else None,
            item.id,
        ]
        for item in containers.items
    ]
    emit_rows(ctx, containers, table("Containers", ["name", "status", "reason", "id"], rows))


@container_app.command(
    "attach", help="Print a container's output from the start and exit with its status."
)
def container_attach(
    ctx: typer.Context,
    container_id: ContainerIdArgument,
    workspace: WorkspaceOption = None,
) -> None:
    client = workloads_client(workspace)
    json_output = json_output_enabled(ctx)
    output: list[str] = []
    finished = attach_container(
        client,
        parse_id(container_id, "CONTAINER_ID"),
        write=output.append if json_output else write_stream,
        terminal=Terminal(quiet=json_output),
    )
    code = finished.exit_code
    reason = finished.stop_reason
    succeeded = code == 0 if code is not None else reason is StopReason.stopped
    outcome: dict[str, JsonValue] = (
        {"exit code": code}
        if code is not None
        else {"reason": reason.value if reason is not None else "not reported"}
    )
    emit(
        ctx,
        payload={**finished.model_dump(mode="json"), "output": "".join(output)},
        view=result_card(
            outcome, title="Container finished", tone="success" if succeeded else "warning"
        ),
    )
    if not succeeded:
        raise typer.Exit(code or 1)


@container_app.command("logs", help="Print the last lines a container wrote.")
def container_logs(
    ctx: typer.Context,
    container_id: ContainerIdArgument,
    tail: TailOption = DEFAULT_TAIL,
    follow: FollowOption = False,
    timestamps: TimestampsOption = False,
    workspace: WorkspaceOption = None,
) -> None:
    client, selected = api_session(workspace)
    container = client.get_container(selected, parse_id(container_id, "CONTAINER_ID"))
    stream = partial(client.stream_output, selected, container)
    print_logs(ctx, stream, tail=tail, follow=follow, timestamps=timestamps)


@snapshot_app.command("create", help="Take a snapshot of a running container.")
def snapshot_create(
    ctx: typer.Context,
    container_id: ContainerIdArgument,
    workspace: WorkspaceOption = None,
) -> None:
    client = workloads_client(workspace)
    snapshot = save_snapshot(client, parse_id(container_id, "CONTAINER_ID"))
    emit(
        ctx,
        payload=snapshot.model_dump(mode="json"),
        view=notice_card(f"Created snapshot {snapshot.id}.", tone="success"),
    )


@snapshot_app.command("delete", help="Delete a snapshot.")
def snapshot_delete(
    ctx: typer.Context,
    snapshot_id: Annotated[str, typer.Argument(metavar="SNAPSHOT_ID", help="ID of the snapshot.")],
    yes: YesOption = False,
    workspace: WorkspaceOption = None,
) -> None:
    snapshot = parse_id(snapshot_id, "SNAPSHOT_ID")
    confirm_destructive(
        ctx,
        subject=f"container snapshot delete `{snapshot}`",
        consequence="Nothing can be restored from this snapshot afterwards.",
        yes=yes,
    )
    workloads_client(workspace).delete_snapshot(snapshot)
    emit_deleted(ctx, snapshot, key="id", notice=f"Deleted snapshot {snapshot}.")


@container_app.command("stop", help="Stop one or more containers.")
def container_stop(
    ctx: typer.Context,
    container_ids: Annotated[
        list[str], typer.Argument(metavar="CONTAINER_ID", help="IDs of the containers.")
    ],
    workspace: WorkspaceOption = None,
) -> None:
    client, selected = api_session(workspace)
    ids = [parse_id(item, "CONTAINER_ID") for item in container_ids]
    found = [client.get_container(selected, container) for container in ids]
    stopped = [client.stop_container(selected, container.id) for container in found]
    emit_list(
        ctx,
        stopped,
        notice_card(
            f"Stopped {len(stopped)} container{'s' if len(stopped) != 1 else ''}.",
            tone="success",
        ),
    )


@machine_app.command("list", help="List joined machines.")
def machine_list(
    ctx: typer.Context,
    workspace: WorkspaceOption = None,
) -> None:
    client, selected = api_session(workspace)
    machines = ComputeApi(client).machines(selected)
    rows: list[list[str]] = [
        [
            item.name,
            ", ".join(item.workspaces),
            _machine_phase(item),
            _machine_hardware(item),
            item.id,
        ]
        for item in machines
    ]
    emit_list(
        ctx, machines, table("Machines", ["name", "workspaces", "status", "type", "id"], rows)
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
    machine: MachineArgument,
    serves: ServesOption,
) -> None:
    response = _account().update_machine(
        machine,
        valid_request(MachineUpdate.model_validate, {"workspaces": list(dict.fromkeys(serves))}),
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
        typer.Argument(metavar="NAME", help="Name workloads pin to; unique across the account."),
    ],
    serves: ServesOption,
    gpu: Annotated[
        list[str] | None,
        typer.Option("--gpu", help="GPU type this machine contributes; repeat for several."),
    ] = None,
    max_cpu: Annotated[
        str | None,
        typer.Option(
            "--max-cpu",
            help="Maximum CPUs to advertise, such as 2 or 1.5; one CPU is one physical core.",
        ),
    ] = None,
    max_memory: Annotated[
        str | None,
        typer.Option("--max-memory", help="Maximum memory to advertise, for example 32Gi."),
    ] = None,
    max_gpus: Annotated[
        int | None,
        typer.Option("--max-gpus", min=0, help="Maximum GPUs to advertise; 0 offers none."),
    ] = None,
    gpu_ids: Annotated[
        list[str] | None,
        typer.Option("--gpu-id", help="GPU index or UUID to offer; repeat for several."),
    ] = None,
    background: Annotated[
        bool,
        typer.Option(
            "--background/--foreground",
            help="Install the agent as a service that keeps running, or run it in this terminal.",
        ),
    ] = True,
    service_manager: Annotated[
        str | None,
        typer.Option("--service-manager", help="Service manager for background installs."),
    ] = None,
    service_name: Annotated[
        str | None,
        typer.Option("--service-name", help="Background service name."),
    ] = None,
    state_dir: Annotated[
        str | None,
        typer.Option("--state-dir", help="Agent state directory."),
    ] = None,
) -> None:
    if gpu_ids and max_gpus is not None:
        raise typer.BadParameter("--gpu-id and --max-gpus cannot both be set")
    if not background and (service_manager is not None or service_name is not None):
        raise typer.BadParameter("--service-manager and --service-name need --background")

    response = _account().join_command(
        valid_request(
            MachineJoinRequest.model_validate,
            {"name": name, "workspaces": list(dict.fromkeys(serves)), "gpu": gpu or []},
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


@machine_app.command("delete", help="Delete a joined machine from the account.")
def machine_delete(ctx: typer.Context, machine: MachineArgument, yes: YesOption = False) -> None:
    confirm_destructive(
        ctx,
        subject=f"machine delete `{machine}`",
        consequence="LazyCloud stops using this machine and the work running on it ends.",
        yes=yes,
    )
    _account().delete_machine(machine)
    emit_deleted(ctx, machine, key="id" if canonical_id(machine) else "name")


__all__ = ["cloud_app", "compute_app", "container_app", "machine_app"]
