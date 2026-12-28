from __future__ import annotations

import math
import threading
from collections.abc import AsyncIterator, Callable, Iterable, Iterator, Mapping
from contextlib import suppress
from dataclasses import dataclass, field
from functools import partial
from typing import TYPE_CHECKING, Any, Never

from lazycloud._shared.deployments import DeploymentKind
from lazycloud.abstractions.deployable import Preparable
from lazycloud.abstractions.pod import Container, ContainerDefinition, ContainerOptions
from lazycloud.abstractions.sandbox_docker import (
    AsyncComposeStack,
    AsyncSandboxDocker,
    ComposeStack,
    SandboxDocker,
)
from lazycloud.abstractions.sandbox_files import AsyncSandboxFiles, SandboxFiles
from lazycloud.abstractions.sandbox_process import (
    SANDBOX_DIR,
    AsyncSandboxProcess,
    SandboxProcess,
    start_process,
)
from lazycloud.aio import AsyncTwin, CallerCancelledError, threaded, to_thread
from lazycloud.clients.api import pages
from lazycloud.clients.workloads import WorkloadsClient
from lazycloud.contracts.api import (
    CreateInstanceRequest,
    NetworkPolicy,
    PodKind,
)
from lazycloud.control import ApiConnection, valid_request, workloads_client
from lazycloud.env import refuse_on_import
from lazycloud.exceptions import (
    SandboxConnectionError,
    SdkError,
)
from lazycloud.programs import WorkloadSource
from lazycloud.results import Network, ProcessInfo, SandboxInfo, SandboxStats
from lazycloud.session.interrupts import (
    Interruption,
    stop_interrupted_container,
    uninterrupted,
)
from lazycloud.session.saving import save_image, save_snapshot
from lazycloud.session.task import retry_transient

if TYPE_CHECKING:
    from pathlib import Path

    from lazycloud.abstractions.image import BuiltImage
    from lazycloud.contracts.api import WorkloadSpec

REQUEST_TIMEOUT_SECONDS = 30.0
READY_TIMEOUT_SECONDS = 120.0
KILL_WAIT_SECONDS = 30.0


@dataclass(kw_only=True, eq=False)
class Sandbox(Preparable, ContainerOptions):
    """The definition of a sandbox, which each `create` starts another container of."""

    command: str | Iterable[str] = ("tail", "-f", "/dev/null")
    ports: Iterable[int] = ()
    """The ports every sandbox made of it exposes."""
    sync_local_dir: bool = False
    ready_timeout: float = READY_TIMEOUT_SECONDS
    """Seconds `create` waits for a sandbox to be ready."""
    _connection: ApiConnection = field(
        default_factory=partial(ApiConnection, timeout_seconds=REQUEST_TIMEOUT_SECONDS),
        init=False,
        repr=False,
    )

    def __post_init__(self) -> None:
        super().__post_init__()
        self.command = self.command or ("tail", "-f", "/dev/null")
        self.ports = tuple(_port(port) for port in self.ports)
        self.ready_timeout = _ready_timeout(self.ready_timeout)
        self._definition = SandboxDefinition(self)

    def create(
        self, *, release_id: str | None = None, ready_timeout: float | None = None
    ) -> SandboxInstance:
        """Start a sandbox and return it once it is ready.

        It is prepared first unless it was already, or `release_id` names what to
        run. One that does not become ready in `ready_timeout` seconds is stopped.
        """
        refuse_on_import("creating a sandbox")
        chosen = release_id if release_id else self._working_release()
        return self._start(CreateInstanceRequest(release_id=chosen), ready_timeout)

    def create_from_snapshot(
        self, snapshot_id: str, *, ready_timeout: float | None = None
    ) -> SandboxInstance:
        """Start a sandbox from a memory snapshot; it runs the release the snapshot was taken of."""
        refuse_on_import("creating a sandbox")
        return self._start(CreateInstanceRequest(snapshot_id=snapshot_id), ready_timeout)

    @property
    def aio(self) -> AsyncSandbox:
        """The same definition for asyncio code."""
        return AsyncSandbox(self)

    @property
    def _client(self) -> WorkloadsClient:
        return WorkloadsClient(*self._connection.session(self._workspace))

    def _start(
        self, request: CreateInstanceRequest, ready_timeout: float | None
    ) -> SandboxInstance:
        client = self._client
        limit = self.ready_timeout if ready_timeout is None else _ready_timeout(ready_timeout)
        started, interrupted = uninterrupted(lambda: client.create_instance(request))
        container_id = started.id
        try:
            if interrupted is not None:
                raise interrupted
            instance = _connect(client, container_id, limit)
            for port in self.ports:
                instance.expose_port(port)
        except (KeyboardInterrupt, SystemExit, CallerCancelledError) as exc:
            stop_interrupted_container(client, container_id, exc)
        except (OSError, SdkError) as exc:
            _stop_unready(client, container_id, exc)
        return instance


class AsyncSandbox(AsyncTwin[Sandbox]):
    __slots__ = ()

    async def create(
        self, *, release_id: str | None = None, ready_timeout: float | None = None
    ) -> SandboxInstance:
        return await _held(
            lambda: self._twin.create(release_id=release_id, ready_timeout=ready_timeout)
        )

    async def create_from_snapshot(
        self, snapshot_id: str, *, ready_timeout: float | None = None
    ) -> SandboxInstance:
        return await _held(
            lambda: self._twin.create_from_snapshot(snapshot_id, ready_timeout=ready_timeout)
        )

    prepare = threaded(Sandbox.prepare)


async def _held(create: Callable[[], SandboxInstance]) -> SandboxInstance:
    import asyncio

    created: list[SandboxInstance] = []
    cancelled = threading.Event()

    def run() -> SandboxInstance:
        created.append(create())
        if cancelled.is_set():
            created[0].stop()
        return created[0]

    try:
        return await to_thread(run)
    except asyncio.CancelledError:
        cancelled.set()
        if created:
            await asyncio.shield(to_thread(created[0].stop))
        raise


class SandboxDefinition(ContainerDefinition[Sandbox]):
    kind = DeploymentKind.sandbox

    def source(self, root: Path) -> WorkloadSource:
        del root
        return WorkloadSource(tree=self.options.sync_local_dir)

    def workload_spec(self, *, source_sha256: str, image: BuiltImage) -> WorkloadSpec:
        options = self.options
        pod: dict[str, Any] = {"kind": PodKind.sandbox, "command": options.command}
        if options.ports:
            pod["ports"] = {str(port): port for port in options.ports}
        return self.container_spec(pod, source_sha256=source_sha256, image=image)


@dataclass(slots=True)
class SandboxInstance(Container):
    """A running sandbox."""

    release_id: str = field(default="", kw_only=True)
    _sandbox_docker: SandboxDocker | None = field(default=None, init=False, repr=False)

    @property
    def files(self) -> SandboxFiles:
        return SandboxFiles(self.id, self._client)

    @property
    def docker(self) -> SandboxDocker:
        """Docker in the sandbox, which the option `docker` gives it."""
        if self._sandbox_docker is None:
            self._sandbox_docker = SandboxDocker(self)
        return self._sandbox_docker

    @property
    def aio(self) -> AsyncSandboxInstance:
        """The same sandbox for asyncio code."""
        return AsyncSandboxInstance(self)

    def run(
        self,
        command: str | Iterable[str],
        *,
        cwd: str = SANDBOX_DIR,
        env: Mapping[str, str] | None = None,
        timeout: float | None = None,
    ) -> ProcessInfo:
        """Run a command and return it once it exited, whatever its exit code.

        A command given as one text is split into words as a shell would, and no
        shell runs it. After `timeout` seconds it is killed and
        `TimeoutError` raised.
        """
        process = self.start(command, cwd=cwd, env=env)
        try:
            return process.wait(timeout)
        except (TimeoutError, CallerCancelledError):
            process.kill()
            process.wait(KILL_WAIT_SECONDS)
            raise

    def start(
        self,
        command: str | Iterable[str],
        *,
        cwd: str = SANDBOX_DIR,
        env: Mapping[str, str] | None = None,
    ) -> SandboxProcess:
        """Start a command and return without waiting for it."""
        return start_process(self._client, self.id, command, cwd=cwd, env=env)

    def run_code(
        self, code: str, *, cwd: str = SANDBOX_DIR, env: Mapping[str, str] | None = None
    ) -> ProcessInfo:
        """`run` Python code. The sandbox's image must have python3."""
        return self.run(["python3", "-c", code], cwd=cwd, env=env)

    def start_code(
        self, code: str, *, cwd: str = SANDBOX_DIR, env: Mapping[str, str] | None = None
    ) -> SandboxProcess:
        """`start` Python code. The sandbox's image must have python3."""
        return self.start(["python3", "-c", code], cwd=cwd, env=env)

    def processes(self) -> list[SandboxProcess]:
        """The commands started in the sandbox."""
        container = self.id
        listed = retry_transient(lambda: self._client.list_processes(container))
        return [
            SandboxProcess(item.pid, item.command, item.process_id, container, self._client)
            for item in listed.processes
        ]

    def expose_port(self, port: int) -> str:
        """Make a port reachable and return its URL."""
        return self._client.expose_port(self.id, port).url

    def urls(self) -> dict[int, str]:
        """The URL of each exposed port."""
        return {item.port: item.url for item in self._client.list_ports(self.id).ports}

    def network(self) -> Network:
        """Where the sandbox may connect."""
        return _network(self._client.network(self.id))

    def set_network(
        self, *, block_network: bool = False, allow_list: Iterable[str] | None = None
    ) -> Network:
        """Replace where the sandbox may connect; without arguments it may connect anywhere."""
        allowed = list(allow_list or ())
        if block_network and allowed:
            raise ValueError("block_network cannot be combined with allow_list")
        policy = valid_request(
            NetworkPolicy.model_validate, {"block_network": block_network, "allow_list": allowed}
        )
        return _network(self._client.set_network(self.id, policy))

    def set_keep_warm(self, keep_warm: int) -> None:
        """Stop the sandbox after `keep_warm` more idle seconds; -1 keeps it until it is stopped."""
        self._client.set_keep_warm(self.id, keep_warm)

    def snapshot(self) -> str:
        """Save the sandbox's memory and files and return the id for `create_from_snapshot`."""
        return save_snapshot(self._client, self.id).id

    def create_image(self) -> str:
        """Save the sandbox's files as an image and return its id, for ``Image(id=...)``."""
        return save_image(self._client, self.id)


class AsyncSandboxInstance(AsyncTwin[SandboxInstance]):
    __slots__ = ()

    @property
    def id(self) -> str:
        return self._twin.id

    @property
    def release_id(self) -> str:
        return self._twin.release_id

    @property
    def files(self) -> AsyncSandboxFiles:
        return self._twin.files.aio

    @property
    def docker(self) -> AsyncSandboxDocker:
        return self._twin.docker.aio

    async def run(
        self,
        command: str | Iterable[str],
        *,
        cwd: str = SANDBOX_DIR,
        env: Mapping[str, str] | None = None,
        timeout: float | None = None,
    ) -> ProcessInfo:
        import asyncio

        starting = asyncio.ensure_future(self.start(command, cwd=cwd, env=env))

        async def end() -> None:
            process = (await starting).aio
            await process.kill()
            await process.wait(KILL_WAIT_SECONDS)

        try:
            return await (await asyncio.shield(starting)).aio.wait(timeout)
        except TimeoutError:
            await end()
            raise
        except asyncio.CancelledError:
            with suppress(OSError, SdkError):
                await asyncio.shield(end())
            raise

    async def run_code(
        self, code: str, *, cwd: str = SANDBOX_DIR, env: Mapping[str, str] | None = None
    ) -> ProcessInfo:
        return await self.run(["python3", "-c", code], cwd=cwd, env=env)

    start = threaded(SandboxInstance.start)
    start_code = threaded(SandboxInstance.start_code)
    processes = threaded(SandboxInstance.processes)
    expose_port = threaded(SandboxInstance.expose_port)
    urls = threaded(SandboxInstance.urls)
    network = threaded(SandboxInstance.network)
    set_network = threaded(SandboxInstance.set_network)
    set_keep_warm = threaded(SandboxInstance.set_keep_warm)
    snapshot = threaded(SandboxInstance.snapshot)
    create_image = threaded(SandboxInstance.create_image)
    attach = threaded(SandboxInstance.attach)
    info = threaded(SandboxInstance.info)
    shell = threaded(SandboxInstance.shell)
    stop = threaded(SandboxInstance.stop)


def connect_sandbox(
    id: str, *, ready_timeout: float | None = None, workspace: str | None = None
) -> SandboxInstance:
    """A sandbox somebody created, once it is ready."""
    limit = READY_TIMEOUT_SECONDS if ready_timeout is None else _ready_timeout(ready_timeout)
    return _connect(_workloads(workspace), id, limit)


async def async_connect_sandbox(
    id: str, *, ready_timeout: float | None = None, workspace: str | None = None
) -> SandboxInstance:
    """`connect_sandbox` for asyncio code."""
    return await to_thread(connect_sandbox, id, ready_timeout=ready_timeout, workspace=workspace)


def sandboxes(app: str | None = None, *, workspace: str | None = None) -> Iterator[SandboxInfo]:
    """The sandboxes of an app, or of every app without one, newest first."""
    client = _workloads(workspace)
    for page in pages(lambda cursor: client.list_sandboxes(app=app, cursor=cursor)):
        yield from page.sandboxes


async def async_sandboxes(
    app: str | None = None, *, workspace: str | None = None
) -> AsyncIterator[SandboxInfo]:
    """`sandboxes` for asyncio code."""
    listed = sandboxes(app, workspace=workspace)
    while (found := await to_thread(next, listed, None)) is not None:
        yield found


def get_sandbox_stats(app: str | None = None, *, workspace: str | None = None) -> SandboxStats:
    """Counts of the sandboxes of an app, or of every app without one."""
    return _workloads(workspace).sandbox_stats(app=app)


async def async_get_sandbox_stats(
    app: str | None = None, *, workspace: str | None = None
) -> SandboxStats:
    """`get_sandbox_stats` for asyncio code."""
    return await to_thread(get_sandbox_stats, app, workspace=workspace)


def delete_snapshot(id: str, *, workspace: str | None = None) -> None:
    """Delete a memory snapshot; refused while a sandbox restoring it has not started."""
    _workloads(workspace).delete_snapshot(id)


async def async_delete_snapshot(id: str, *, workspace: str | None = None) -> None:
    """`delete_snapshot` for asyncio code."""
    await to_thread(delete_snapshot, id, workspace=workspace)


def _workloads(workspace: str | None) -> WorkloadsClient:
    return workloads_client(workspace, timeout_seconds=REQUEST_TIMEOUT_SECONDS)


def _connect(client: WorkloadsClient, id: str, ready_timeout: float) -> SandboxInstance:
    try:
        ready = client.wait_until_ready(id, timeout_seconds=ready_timeout)
    except (OSError, SdkError) as exc:
        raise SandboxConnectionError(
            f"sandbox {id} did not become ready: {exc}", container_id=id
        ) from exc
    return SandboxInstance(
        id, workspace=client.workspace, release_id=ready.release_id, _connected=client
    )


def _stop_unready(client: WorkloadsClient, id: str, problem: Exception) -> Never:
    def stop() -> object:
        return client.api.stop_container(client.workspace, id)

    failure = str(problem)
    cleanup_error: Exception | None = None
    interrupted: Interruption | None = None
    try:
        _, interrupted = uninterrupted(stop)
    except (OSError, SdkError) as exc:
        cleanup_error = exc
        failure = f"{failure}; it could not be stopped: {exc}"
    if interrupted is not None:
        raise interrupted from problem
    raise SandboxConnectionError(failure, container_id=id, cleanup_error=cleanup_error) from problem


def _network(policy: NetworkPolicy) -> Network:
    return Network(block_network=policy.block_network, allow_list=policy.allow_list)


def _ready_timeout(value: float) -> float:
    if not math.isfinite(value) or value < 0:
        raise ValueError("ready_timeout must be a finite non-negative number")
    return float(value)


def _port(port: int) -> int:
    if isinstance(port, bool) or not isinstance(port, int) or not 1 <= port <= 65535:
        raise ValueError("sandbox ports must be integers between 1 and 65535")
    return port


__all__ = [
    "AsyncComposeStack",
    "AsyncSandbox",
    "AsyncSandboxDocker",
    "AsyncSandboxFiles",
    "AsyncSandboxInstance",
    "AsyncSandboxProcess",
    "ComposeStack",
    "Sandbox",
    "SandboxDocker",
    "SandboxFiles",
    "SandboxInstance",
    "SandboxProcess",
    "async_connect_sandbox",
    "async_delete_snapshot",
    "async_get_sandbox_stats",
    "async_sandboxes",
    "connect_sandbox",
    "delete_snapshot",
    "get_sandbox_stats",
    "sandboxes",
]
