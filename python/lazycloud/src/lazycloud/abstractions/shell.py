from __future__ import annotations

from lazycloud.abstractions.workspace_sync import ContainerWorkspaceSyncer
from lazycloud.clients.workloads import WorkloadsClient
from lazycloud.contracts.api import CreateInstanceRequest
from lazycloud.session.interrupts import stop_interrupted_container, uninterrupted
from lazycloud.terminal_shell import InteractiveShell

SHELL_READY_TIMEOUT_SECONDS = 600.0


def shell_of_release(
    client: WorkloadsClient,
    release_id: str,
    *,
    sync_dir: str | None = None,
    interactive: InteractiveShell | None = None,
) -> int:
    request = CreateInstanceRequest(release_id=release_id, shell=True)
    instance, interrupted = uninterrupted(lambda: client.create_instance(request))
    try:
        if interrupted is not None:
            raise interrupted
        return shell_of_container(client, instance.id, sync_dir=sync_dir, interactive=interactive)
    except KeyboardInterrupt as exc:
        stop_interrupted_container(client, instance.id, exc)


def shell_of_container(
    client: WorkloadsClient,
    container_id: str,
    *,
    sync_dir: str | None = None,
    interactive: InteractiveShell | None = None,
) -> int:
    client.wait_until_ready(container_id, timeout_seconds=SHELL_READY_TIMEOUT_SECONDS)
    syncer = None
    if sync_dir:
        syncer = ContainerWorkspaceSyncer(
            container_id=container_id, local_dir=sync_dir, client=client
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


__all__ = ["shell_of_container", "shell_of_release"]
