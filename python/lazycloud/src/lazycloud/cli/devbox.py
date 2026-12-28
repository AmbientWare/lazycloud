from __future__ import annotations

import shlex
import time
from typing import Annotated, assert_never

import typer

from lazycloud._shared.resources import binary_size
from lazycloud._shared.ssh import SSH_HOST_LIST_LIMIT
from lazycloud._terminal.cards import notice_card, result_card
from lazycloud._terminal.formatting import cpus
from lazycloud.agents import AGENT_INSTALLATIONS, Agent
from lazycloud.cli.components.errors import ClientError
from lazycloud.cli.components.options import AppOption, LimitOption, WorkspaceOption
from lazycloud.cli.components.output import (
    emit,
    emit_rows,
    first_rows,
    refuse_json,
    table,
    write_stream,
)
from lazycloud.cli.components.progress import CONNECTING_POLL_SECONDS
from lazycloud.cli.control import selected_app
from lazycloud.cli.disks import disk_failure
from lazycloud.cli.ssh import (
    cancel_devbox_start,
    ssh_connection,
    unreachable_pod,
)
from lazycloud.clients.workloads import WorkloadsClient
from lazycloud.contracts.api import Devbox, DevboxPhase, DevboxState, PodRole, SshHost
from lazycloud.control import workloads_client
from lazycloud.session.agent_login import LoginOutcome, login_agent
from lazycloud.session.interrupts import uninterrupted
from lazycloud.session.ssh import run_ssh
from lazycloud.terminal import Terminal

devbox_app = typer.Typer(help="Connect to, start and stop devboxes.")

NameArgument = Annotated[str, typer.Argument(metavar="NAME", help="Name of the devbox.")]


@devbox_app.command("list")
def devbox_list(
    ctx: typer.Context,
    app: AppOption = None,
    limit: LimitOption = 100,
    workspace: WorkspaceOption = None,
) -> None:
    """List deployed devboxes without starting them."""
    client = workloads_client(workspace)
    app = selected_app(client.api, client.workspace, app)
    rows = first_rows(
        lambda cursor, size: client.ssh_hosts(
            app=app, role=PodRole.devbox, limit=size, cursor=cursor
        ),
        lambda page: page.hosts,
        limit,
        page_size=SSH_HOST_LIST_LIMIT,
    )
    view = table("devboxes", ["name", "app"], [[host.pod, host.app] for host in rows.items])
    emit_rows(ctx, rows, view)


@devbox_app.command("login")
def devbox_login(
    ctx: typer.Context,
    name: NameArgument,
    agent: Annotated[Agent, typer.Argument(metavar="AGENT", help=f"One of {', '.join(Agent)}.")],
    app: AppOption = None,
    workspace: WorkspaceOption = None,
) -> None:
    """Sign a coding agent in through your browser; the login stays on the devbox disk."""
    refuse_json(ctx, "an interactive login")
    installation = AGENT_INSTALLATIONS[agent]
    label = installation.name
    if agent is Agent.pi:
        write_stream(
            "In Pi, run /login and choose your provider's browser login. Exit Pi when done.\n"
        )
    elif agent is Agent.opencode:
        write_stream("Choose your provider and its browser login method.\n")
    with ssh_connection(name, app=app, workspace=workspace, role=PodRole.devbox) as (
        access,
        host,
    ):
        outcome = login_agent(access.paths.config, host.alias, agent)
    options = [*(["--app", app] if app else []), *(["--workspace", workspace] if workspace else [])]
    retry = shlex.join(["lazycloud", "devbox", "login", name, agent.value, *options])
    match outcome:
        case LoginOutcome.signed_in:
            emit(
                ctx,
                payload={"agent": agent.value, "outcome": outcome.value},
                view=notice_card(
                    f"{label} is signed in on {name}.",
                    tone="success",
                    hint=f"Start it on {name} with `{installation.login_command[0]}`.",
                ),
            )
            try:
                connect = typer.confirm(f"Open a shell on {name} now?", default=True, err=True)
            except typer.Abort:
                connect = False
            if connect:
                with ssh_connection(name, app=app, workspace=workspace, role=PodRole.devbox) as (
                    access,
                    host,
                ):
                    raise typer.Exit(run_ssh(access.paths.config, host.alias, []))
        case LoginOutcome.not_signed_in:
            raise ClientError(
                f"{label} did not save a new login on {name}.",
                type="agent_login_incomplete",
                title="Login not finished",
                hint=f"Finish the browser sign-in, then retry: {retry}",
            )
        case LoginOutcome.unverified:
            status = shlex.join(installation.status_command or ())
            raise ClientError(
                f"{label} on {name} did not report whether it is signed in.",
                type="agent_login_unverified",
                title="Login not verified",
                hint=f"Run `{status}` inside the devbox, or retry: {retry}",
            )
        case LoginOutcome.missing_tools:
            raise ClientError(
                f"{label} cannot log in on {name} until the tools above are installed.",
                type="agent_login_missing_tools",
                title="Login not started",
                hint=f"Install them inside the devbox, then retry: {retry}",
            )
        case LoginOutcome.interrupted:
            raise ClientError(
                f"Login for {label} on {name} was cancelled.",
                type="agent_login_cancelled",
                title="Login cancelled",
                hint=f"Retry: {retry}",
                exit_code=130,
            )
        case LoginOutcome.disconnected:
            status_command = shlex.join(["lazycloud", "devbox", "show", name, *options])
            raise ClientError(
                f"The connection to {name} closed before {label} finished logging in.",
                type="agent_login_disconnected",
                title="Connection lost",
                hint=f"Check `{status_command}`, then retry: {retry}",
            )
        case LoginOutcome.failed:
            raise ClientError(
                f"The login script for {label} failed on {name}.",
                type="agent_login_failed",
                title="Login failed",
                hint=f"Check the messages above, then retry: {retry}",
            )
        case _:
            assert_never(outcome)


@devbox_app.command("show")
def devbox_show(
    ctx: typer.Context,
    name: NameArgument,
    app: AppOption = None,
    workspace: WorkspaceOption = None,
) -> None:
    """Show live state and resources without starting a devbox."""
    client = workloads_client(workspace)
    host = _devbox_host(client, name, app)
    box = client.devbox(host.app, host.pod)
    resources = box.resources
    if resources is None:
        raise ClientError(f"'{name}' is no longer a devbox; see `lazycloud devbox list`")
    emit(
        ctx,
        payload=box.model_dump(mode="json"),
        view=result_card(
            {
                "status": box.phase.value,
                "cpu": cpus(resources.cpu_millis),
                "memory": binary_size(resources.memory_mib * 1024**2),
                "disk": (
                    binary_size(box.disk.size_bytes)
                    if box.disk
                    else binary_size(resources.disk_mib * 1024**2)
                    if resources.disk_mib
                    else None
                ),
                "connections": box.open_connections,
                **(
                    {"disk failure": disk_failure(box.disk.failure)}
                    if box.disk and box.disk.failure
                    else {}
                ),
            },
            title=f"{client.workspace}/{host.app}/{name}",
            message=box.phase_reason or "",
        ),
    )


@devbox_app.command("start")
def devbox_start(
    ctx: typer.Context,
    name: NameArgument,
    app: AppOption = None,
    workspace: WorkspaceOption = None,
) -> None:
    """Start a devbox and wait until it runs. Ctrl-C while it starts stops it."""
    client = workloads_client(workspace)
    host = _devbox_host(client, name, app)
    box, interrupted = uninterrupted(lambda: client.start_devbox(host.app, host.pod))
    try:
        if interrupted is not None:
            raise interrupted
        box = _wait_running(client, host, box)
    except KeyboardInterrupt:
        cancel_devbox_start(client, host.app, host.pod)
        raise
    emit(
        ctx,
        payload=box.model_dump(mode="json"),
        view=notice_card(f"{name} is running; connect with `{box.ssh_command}`.", tone="success"),
    )


@devbox_app.command("stop")
def devbox_stop(
    ctx: typer.Context,
    name: NameArgument,
    app: AppOption = None,
    workspace: WorkspaceOption = None,
) -> None:
    """Stop a devbox and save its disk. The next connection wakes it.

    `workload stop` instead refuses connections until `workload start`.
    """
    client = workloads_client(workspace)
    host = _devbox_host(client, name, app)
    box = client.stop_devbox(host.app, host.pod)
    emit(
        ctx,
        payload=box.model_dump(mode="json"),
        view=notice_card(f"Stopped {name}.", tone="success"),
    )


def _devbox_host(client: WorkloadsClient, name: str, app: str | None) -> SshHost:
    app = selected_app(client.api, client.workspace, app)
    matches = client.ssh_hosts(app=app, pod=name, role=PodRole.devbox, limit=2)
    if not matches.hosts:
        raise unreachable_pod(client, name, app=app)
    if len(matches.hosts) > 1 or matches.next_cursor:
        raise ClientError(f"Several apps have a devbox named {name}; select one with --app")
    return matches.hosts[0]


def _wait_running(client: WorkloadsClient, host: SshHost, box: Devbox) -> Devbox:
    earlier = box.failed_container_id
    with Terminal().step("Starting", host.pod) as step:
        while box.state is not DevboxState.running:
            failed = box.failed_container_id
            if box.phase is DevboxPhase.failed and (failed is None or failed != earlier):
                raise ClientError(
                    f"{host.pod} failed to start: {box.phase_reason or 'see its start logs'}",
                    type="devbox_start_failed",
                    hint=(
                        "It stops trying after a few failed starts in a row; "
                        f"`lazycloud devbox stop {host.pod}` stops it sooner."
                    ),
                )
            if box.phase is DevboxPhase.stopped:
                raise ClientError(
                    f"{host.pod} stopped before it was running", type="devbox_stopped"
                )
            step.update(f"{host.pod} · {box.phase.value.replace('_', ' ')}")
            time.sleep(CONNECTING_POLL_SECONDS)
            box = client.devbox(host.app, host.pod)
    return box
