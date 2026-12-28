from __future__ import annotations

import time
from uuid import UUID

from lazycloud.abstractions.workspace_sync import ContainerWorkspaceSyncer
from lazycloud.clients.workloads import CONNECT_WAIT_SECONDS, WorkloadsClient
from lazycloud.contracts.api import CreateInstanceRequest, ErrorCode
from lazycloud.exceptions import ApiError, SdkError
from lazycloud.session.interrupts import stop_interrupted_container, uninterrupted
from lazycloud.terminal_shell import InteractiveShell

SHELL_READY_TIMEOUT_SECONDS = 600.0
SHELL_READY_RETRY_SECONDS = 0.5


def shell_of_release(
    client: WorkloadsClient,
    release_id: UUID,
    *,
    sync_dir: str | None = None,
    interactive: InteractiveShell | None = None,
) -> int:
    """Open a shell in a container of its own, which stops when the shell ends."""
    request = CreateInstanceRequest(release_id=release_id, shell=True)
    instance, interrupted = uninterrupted(lambda: client.create_instance(request))
    try:
        if interrupted is not None:
            raise interrupted
        return shell_of_container(client, instance.id, sync_dir=sync_dir, interactive=interactive)
    except KeyboardInterrupt as exc:
        stop_interrupted_container(client, str(instance.id), exc)


def shell_of_container(
    client: WorkloadsClient,
    container_id: UUID,
    *,
    sync_dir: str | None = None,
    interactive: InteractiveShell | None = None,
) -> int:
    """Open a shell on this terminal in a container and return its exit status."""
    wait_until_ready(
        client,
        container_id,
        timeout_seconds=SHELL_READY_TIMEOUT_SECONDS,
        retry_seconds=SHELL_READY_RETRY_SECONDS,
    )
    syncer = None
    if sync_dir:
        syncer = ContainerWorkspaceSyncer(
            container_id=str(container_id), local_dir=sync_dir, client=client
        )
        syncer.sync_once()
        syncer.start()
    try:
        status = (interactive or InteractiveShell()).run(
            url=lambda cols, rows, term: client.shell_url(
                container_id, cols=cols, rows=rows, term=term
            ),
            token=client.api.token,
            open_timeout_seconds=client.api.timeout_seconds,
            check_health=syncer.raise_if_failed if syncer is not None else None,
        )
    finally:
        if syncer is not None:
            syncer.stop()
    if syncer is not None:
        syncer.raise_if_failed()
    return status


def wait_until_ready(
    client: WorkloadsClient,
    container_id: UUID,
    *,
    timeout_seconds: float,
    retry_seconds: float,
) -> None:
    deadline = time.monotonic() + timeout_seconds
    while True:
        remaining = deadline - time.monotonic()
        try:
            client.connect(
                container_id, wait_seconds=max(0, int(min(CONNECT_WAIT_SECONDS, remaining)))
            )
        except ApiError as exc:
            if exc.code is ErrorCode.conflict:
                raise SdkError(f"container {container_id} stopped: {exc.message}") from exc
            if exc.code is not ErrorCode.unavailable:
                raise
            if deadline - time.monotonic() <= 0:
                raise SdkError(
                    f"container {container_id} did not become ready within "
                    f"{timeout_seconds:g} seconds: {exc.message}"
                ) from exc
            time.sleep(min(retry_seconds, max(0.0, deadline - time.monotonic())))
            continue
        return


__all__ = ["shell_of_container", "shell_of_release", "wait_until_ready"]
