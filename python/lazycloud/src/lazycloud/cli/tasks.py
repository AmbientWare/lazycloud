from __future__ import annotations

from functools import partial
from typing import Annotated

import typer
from pydantic import JsonValue

from lazycloud._shared.serialization import to_json_value
from lazycloud._terminal.cards import notice_card, result_card
from lazycloud._terminal.formatting import timestamp
from lazycloud._terminal.streams import console
from lazycloud.cli.components.errors import ClientError
from lazycloud.cli.components.ids import parse_id
from lazycloud.cli.components.options import (
    DEFAULT_TAIL,
    AppOption,
    FollowOption,
    LimitOption,
    ResultOutputOption,
    TailOption,
    TimestampsOption,
    WorkspaceOption,
)
from lazycloud.cli.components.output import (
    emit,
    emit_rows,
    first_rows,
    json_output_enabled,
    table,
)
from lazycloud.cli.components.results import emit_result
from lazycloud.cli.control import api_session, selected_app
from lazycloud.cli.logs import print_logs
from lazycloud.clients.api import pages
from lazycloud.exceptions import ApiError
from lazycloud.session.task import TERMINAL_STATUSES, task_from_id

PAGE_ROWS = 1000

task_app = typer.Typer(help="Inspect and manage tasks.")

TaskIdArgument = Annotated[str, typer.Argument(metavar="TASK_ID", help="ID of the task.")]


@task_app.command("list", help="List recent tasks.")
def task_list(
    ctx: typer.Context,
    limit: LimitOption = 100,
    app: AppOption = None,
    workspace: WorkspaceOption = None,
) -> None:
    client, selected_workspace = api_session(workspace=workspace)
    name = selected_app(client, selected_workspace, app)
    tasks = first_rows(
        pages(
            lambda cursor: client.list_tasks(
                selected_workspace, app=name, limit=min(PAGE_ROWS, limit), cursor=cursor
            )
        ),
        lambda page: page.tasks,
        limit,
    )
    rows: list[list[object]] = [
        [item.function, item.status.value, timestamp(item.created_at), str(item.id)]
        for item in tasks.items
    ]
    emit_rows(ctx, tasks, table("Tasks", ["workload", "status", "created", "id"], rows))


@task_app.command("show", help="Show one task and its current state.")
def task_show(
    ctx: typer.Context,
    task_id: TaskIdArgument,
    workspace: WorkspaceOption = None,
) -> None:
    client, selected_workspace = api_session(workspace=workspace)
    task = client.get_task(selected_workspace, parse_id(task_id, "TASK_ID"))
    summary: dict[str, JsonValue] = {
        "workload": task.function,
        "status": task.status.value,
        "created": timestamp(task.created_at),
    }
    if task.max_attempts > 1:
        summary["attempt"] = f"{max(task.attempts, 1)} of {task.max_attempts}"
    if task.preemptions > 0:
        summary["preempted"] = task.preemptions
    if task.started_at is not None:
        summary["started"] = timestamp(task.started_at)
    if task.finished_at is not None:
        summary["finished"] = timestamp(task.finished_at)
    if task.container_id is not None:
        summary["container"] = str(task.container_id)
    if task.failure is not None:
        failure = task.failure
        summary["error"] = f"{failure.type}: {failure.message}" if failure.type else failure.message
    emit(ctx, payload=task.model_dump(mode="json"), view=result_card(to_json_value(summary)))


@task_app.command("result", help="Wait for a task to finish and print its result.")
def task_result(
    ctx: typer.Context,
    task_id: TaskIdArgument,
    wait: Annotated[
        bool,
        typer.Option("--wait/--no-wait", help="Wait for the task, or read it as it is now."),
    ] = True,
    timeout: Annotated[
        float | None, typer.Option("--timeout", min=0, help="Seconds to wait at most.")
    ] = None,
    workspace: WorkspaceOption = None,
    output: ResultOutputOption = None,
) -> None:
    if timeout is not None and not wait:
        raise typer.BadParameter("--timeout cannot be used with --no-wait")
    task = task_from_id(task_id, workspace=workspace)
    if not wait:
        result = task.result()
    elif json_output_enabled(ctx):
        result = task.wait(timeout)
    else:
        with console.status(f"Waiting for task {task_id}…"):
            result = task.wait(timeout)
    status = result.task.status
    if status not in TERMINAL_STATUSES:
        emit(
            ctx,
            payload=result.task.model_dump(mode="json"),
            view=notice_card(
                f"Task {task_id} is {status.value}.",
                hint=f"Run `lazycloud task result {task_id}` to wait for it.",
            ),
        )
        return
    if result.error is not None:
        raise result.error
    emit_result(ctx, result.value, output=output)


@task_app.command("logs", help="Print what a task wrote.")
def task_logs(
    ctx: typer.Context,
    task_id: TaskIdArgument,
    tail: TailOption = DEFAULT_TAIL,
    follow: FollowOption = False,
    timestamps: TimestampsOption = False,
    workspace: WorkspaceOption = None,
) -> None:
    client, selected_workspace = api_session(workspace=workspace)
    stream = partial(client.stream_task_logs, selected_workspace, parse_id(task_id, "TASK_ID"))
    print_logs(ctx, stream, tail=tail, follow=follow, timestamps=timestamps)


@task_app.command("rerun", help="Submit a task's input again to the release it ran on.")
def task_rerun(
    ctx: typer.Context,
    task_id: TaskIdArgument,
    workspace: WorkspaceOption = None,
) -> None:
    client, selected_workspace = api_session(workspace=workspace)
    task = client.rerun_task(selected_workspace, parse_id(task_id, "TASK_ID"))
    emit(
        ctx,
        payload=task.model_dump(mode="json"),
        view=notice_card(
            f"Started task {task.id}.",
            hint=f"`lazycloud task result {task.id}` waits for its result.",
            tone="success",
        ),
    )


@task_app.command("cancel", help="Cancel one or more tasks.")
def task_cancel(
    ctx: typer.Context,
    task_ids: Annotated[list[str], typer.Argument(metavar="TASK_ID", help="IDs of the tasks.")],
    workspace: WorkspaceOption = None,
) -> None:
    client, selected_workspace = api_session(workspace=workspace)
    response = client.cancel_tasks(
        selected_workspace, list(dict.fromkeys(parse_id(item, "TASK_ID") for item in task_ids))
    )
    finished: dict[str, JsonValue] = {}
    unknown: list[str] = []
    for task_id in response.skipped:
        try:
            finished[str(task_id)] = client.get_task(selected_workspace, task_id).status.value
        except ApiError as exc:
            if exc.status_code != 404:
                raise
            unknown.append(str(task_id))
    summary: dict[str, JsonValue] = {"cancelled": len(response.cancelled)}
    if finished:
        summary["already finished"] = finished
    if unknown:
        summary["unknown"] = list(unknown)
    emit(
        ctx,
        payload=response.model_dump(mode="json"),
        view=result_card(
            summary,
            title="Tasks cancelled" if response.cancelled else "Nothing cancelled",
            tone="warning" if response.skipped else "success",
        ),
    )
    if unknown:
        raise ClientError(
            f"no such task: {', '.join(unknown)}", type="not_found", title="Task not found"
        )


__all__ = ["task_app"]
