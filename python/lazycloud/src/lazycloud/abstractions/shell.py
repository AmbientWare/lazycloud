from __future__ import annotations

import time
from dataclasses import dataclass, field
from uuid import UUID

from lazycloud.abstractions.workspace_sync import ContainerWorkspaceSyncer
from lazycloud.clients.api import ApiError
from lazycloud.clients.workloads import CONNECT_WAIT_SECONDS, WorkloadsClient
from lazycloud.contracts.api import CreateInstanceRequest, ErrorCode
from lazycloud.control import ControlClientBinding, ControlClientConfig, workloads_client
from lazycloud.session.interrupts import stop_interrupted_container, uninterrupted
from lazycloud.terminal_shell import InteractiveShell, ShellConnectionError

SHELL_READY_TIMEOUT_SECONDS = 600.0
SHELL_READY_RETRY_SECONDS = 0.5


@dataclass(frozen=True, slots=True)
class ShellSession:
    container_id: str
    stub_id: str
    syncer: ContainerWorkspaceSyncer | None = field(default=None, repr=False)
    standalone: bool = False


@dataclass(slots=True)
class Shell(ControlClientBinding[WorkloadsClient]):
    client: WorkloadsClient | None = None
    workspace: str | None = None
    timeout_seconds: float = 10.0
    interactive_shell: InteractiveShell | None = None
    ready_timeout_seconds: float = SHELL_READY_TIMEOUT_SECONDS
    ready_retry_seconds: float = SHELL_READY_RETRY_SECONDS

    def _connect(self, config: ControlClientConfig) -> WorkloadsClient:
        return workloads_client(config)

    def create_standalone(self, stub_id: str, *, sync_dir: str | None = None) -> ShellSession:
        client = self.control_client
        instance, interrupted = uninterrupted(
            lambda: client.create_instance(
                CreateInstanceRequest(release_id=UUID(stub_id), shell=True)
            )
        )
        container_id = str(instance.id)
        try:
            if interrupted is not None:
                raise interrupted
            syncer = self._copied(container_id, sync_dir)
        except KeyboardInterrupt as exc:
            stop_interrupted_container(self.control_client, container_id, exc)
        return ShellSession(container_id, str(instance.release_id), syncer, standalone=True)

    def create_existing(self, container_id: str, *, sync_dir: str | None = None) -> ShellSession:
        client = self.control_client
        container = client.api.get_container(client.workspace, UUID(container_id))
        syncer = self._copied(container_id, sync_dir)
        return ShellSession(container_id, str(container.release_id), syncer)

    def connect(self, session: ShellSession) -> int:
        client = self.control_client
        container_id = UUID(session.container_id)
        try:
            wait_until_ready(
                client,
                container_id,
                timeout_seconds=self.ready_timeout_seconds,
                retry_seconds=self.ready_retry_seconds,
            )
        except KeyboardInterrupt as exc:
            if session.standalone:
                stop_interrupted_container(self.control_client, session.container_id, exc)
            raise
        terminal = self.interactive_shell or InteractiveShell()
        syncer = session.syncer
        if syncer is not None:
            syncer.start()
        try:
            result = terminal.run(
                url=lambda cols, rows, term: client.shell_url(
                    container_id, cols=cols, rows=rows, term=term
                ),
                token=client.api.token,
                open_timeout_seconds=self._config().timeout_seconds,
                check_health=syncer.raise_if_failed if syncer is not None else None,
            )
        finally:
            if syncer is not None:
                syncer.stop()
        if syncer is not None:
            syncer.raise_if_failed()
        return result

    def _copied(self, container_id: str, sync_dir: str | None) -> ContainerWorkspaceSyncer | None:
        if not sync_dir:
            return None
        client = self.control_client
        wait_until_ready(
            client,
            UUID(container_id),
            timeout_seconds=self.ready_timeout_seconds,
            retry_seconds=self.ready_retry_seconds,
        )
        syncer = ContainerWorkspaceSyncer(
            container_id=container_id, local_dir=sync_dir, client=client
        )
        syncer.sync_once()
        return syncer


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
                msg = f"container {container_id} stopped: {exc.message}"
                raise ShellConnectionError(msg) from exc
            if exc.code is not ErrorCode.unavailable:
                raise
            if deadline - time.monotonic() <= 0:
                msg = (
                    f"container {container_id} did not become ready within "
                    f"{timeout_seconds:g} seconds: {exc.message}"
                )
                raise ShellConnectionError(msg) from exc
            time.sleep(min(retry_seconds, max(0.0, deadline - time.monotonic())))
            continue
        return


__all__ = ["Shell", "ShellSession", "wait_until_ready"]
