from __future__ import annotations

from collections.abc import Callable, Iterator, Sequence
from dataclasses import dataclass, field
from datetime import datetime
from pathlib import Path
from typing import TYPE_CHECKING, Any
from uuid import UUID

from pydantic import ValidationError

from lazycloud._shared.deployment_records import (
    DEFAULT_POD_CPU,
    DEFAULT_WORKLOAD_PREEMPTIBLE,
    CpuRequest,
    MemoryRequest,
)
from lazycloud._shared.deployments import DeploymentKind
from lazycloud._shared.disks import DISK_ROOT_MOUNT_PATH
from lazycloud.abstractions.disk import disk_mounts
from lazycloud.abstractions.metadata import WorkloadOptions
from lazycloud.clients.workloads import WorkloadsClient
from lazycloud.contracts.api import (
    AllowListItem,
    CheckpointSpec,
    CommandItem,
    ContainerState,
    CreateInstanceRequest,
    DiskMountSpec,
    HealthCheck,
    PodKind,
    PodSpec,
    StopReason,
    Workload,
    WorkloadKind,
    WorkloadSpec,
)
from lazycloud.contracts.api import Container as ApiContainer
from lazycloud.control import resolve_control_client_config, workloads_client
from lazycloud.env import refuse_on_import
from lazycloud.exceptions import SdkError
from lazycloud.programs import AppFunctions, WorkloadSource
from lazycloud.session.task import follow_log_stream
from lazycloud.terminal import Terminal

if TYPE_CHECKING:
    from lazycloud.abstractions.image import ImageBuildResult
    from lazycloud.abstractions.shell import ShellSession
    from lazycloud.contracts.api import Deployment


class PodOperationError(SdkError):
    pass


@dataclass(slots=True)
class PodInstance:
    container_id: str
    timeout_seconds: int
    """Idle seconds it stops after, or -1 when it stays up until it is stopped."""
    stub_id: str = ""
    url: str = ""
    expires_at: datetime | None = None
    _client: WorkloadsClient | None = field(default=None, repr=False)

    def terminate(self) -> bool:
        if self._client is None:
            msg = "a workloads client is required to terminate a pod instance"
            raise PodOperationError(msg)
        try:
            self._client.api.stop_container(self._client.workspace, UUID(self.container_id))
        except SdkError as exc:
            raise PodOperationError(str(exc)) from exc
        return True


@dataclass(frozen=True, slots=True)
class ContainerAttachment:
    """What an attached container wrote and how it ended."""

    container_id: str
    output: str
    exit_code: int | None
    stop_reason: StopReason | None
    exit_message: str | None = None


@dataclass(slots=True)
class Container:
    container_id: str
    client: WorkloadsClient | None = None
    workspace: str | None = None
    timeout_seconds: float = 10.0
    terminal: Terminal | None = None

    @property
    def control_client(self) -> WorkloadsClient:
        if self.client is None:
            self.client = workloads_client(
                resolve_control_client_config(
                    workspace=self.workspace, timeout_seconds=self.timeout_seconds
                )
            )
        return self.client

    def attach(
        self,
        *,
        container_id: str | None = None,
        sync_dir: str | None = None,
        hide_logs: bool = False,
    ) -> ContainerAttachment:
        """Print the container's output until it stops, syncing `sync_dir` into it meanwhile."""
        terminal = self.terminal or Terminal()
        try:
            return attach_container(
                self.control_client,
                UUID(container_id or self.container_id),
                write=None if hide_logs else terminal.write,
                sync_dir=sync_dir,
                terminal=terminal,
            )
        except PodOperationError:
            raise
        except (SdkError, ValueError) as exc:
            raise PodOperationError(str(exc)) from exc


def attach_container(
    client: WorkloadsClient,
    container_id: UUID,
    *,
    write: Callable[[str], None] | None,
    terminal: Terminal,
    sync_dir: str | None = None,
) -> ContainerAttachment:
    from lazycloud.abstractions.workspace_sync import ContainerWorkspaceSyncer

    container = client.api.get_container(client.workspace, container_id)
    syncer = (
        ContainerWorkspaceSyncer(
            container_id=str(container_id), local_dir=sync_dir, client=client, terminal=terminal
        )
        if sync_dir
        else None
    )
    output: list[str] = []
    try:
        if syncer is not None:
            syncer.sync_once()
            syncer.start()
        for line in _container_lines(client, container):
            output.append(line)
            if write is not None:
                write(line)
    finally:
        if syncer is not None:
            syncer.stop()
    finished = client.api.get_container(client.workspace, container_id)
    if finished.state is not ContainerState.stopped:
        raise PodOperationError("container attach stream ended before the container completed")
    if syncer is not None:
        syncer.raise_if_failed()
    return ContainerAttachment(
        container_id=str(container_id),
        output="".join(output),
        exit_code=finished.exit_code,
        stop_reason=finished.stop_reason,
        exit_message=finished.exit_message,
    )


def _container_lines(client: WorkloadsClient, container: ApiContainer) -> Iterator[str]:
    entries = follow_log_stream(
        lambda after: client.api.stream_output(
            client.workspace, container, after=after, follow=True
        )
    )
    for entry in entries:
        yield entry.data if entry.data.endswith("\n") else f"{entry.data}\n"


@dataclass(slots=True)
class Pod(WorkloadOptions):
    _app_slug: str = field(repr=False)
    name: str = "pod"
    command: list[str] = field(default_factory=list)
    ports: dict[str, int] = field(default_factory=dict)
    cpu: CpuRequest | None = DEFAULT_POD_CPU
    memory: MemoryRequest | None = "128Mi"
    keep_warm: int | None = None
    disks: list[DiskMountSpec] = field(default_factory=list)
    authorized: bool = False
    checkpoint_enabled: bool = False
    checkpoint_readiness_path: str | None = None
    checkpoint_readiness_port: int | None = None
    checkpoint_readiness_timeout_seconds: int | None = None
    checkpoint_readiness_interval_seconds: float | None = None
    health_check_path: str | None = None
    health_check_port: int | None = None
    tcp: bool = False
    ssh: bool | None = False
    block_network: bool = False
    allow_list: list[str] | None = None
    preemptible: bool | None = DEFAULT_WORKLOAD_PREEMPTIBLE
    devbox: bool = False
    root_disk_bytes: int | None = None
    stub_id: str = field(default="", init=False)
    client: WorkloadsClient | None = field(default=None, init=False, repr=False)
    workspace: str | None = field(default=None, init=False)
    terminal: Terminal | None = field(default=None, init=False, repr=False)

    @property
    def kind(self) -> DeploymentKind:
        return DeploymentKind.Pod

    def __post_init__(self) -> None:
        self.command = [str(item) for item in self.command or ()]
        self.ports = dict(self.ports or {})
        self.disks = disk_mounts(self.disks or ())
        WorkloadOptions.__post_init__(self)
        if self.checkpoint_enabled and (
            not (self.checkpoint_readiness_path or "").startswith("/")
            or not self.checkpoint_readiness_port
        ):
            raise ValueError(
                "checkpoint_enabled Pods require checkpoint_readiness_path and "
                "checkpoint_readiness_port"
            )
        if self.health_check_port and not self.health_check_path:
            raise ValueError("health_check_port needs a health_check_path to request")
        if self.health_check_path and not self.health_check_path.startswith("/"):
            raise ValueError("health_check_path must be absolute")

    @property
    def resource_name(self) -> str:
        return self.name

    def client_contract(self) -> None:
        return None

    def source(self, root: Path) -> WorkloadSource:
        del root
        return WorkloadSource()

    def workload_spec(self, *, source_sha256: str, image: ImageBuildResult) -> WorkloadSpec:
        pod = PodSpec(kind=PodKind.devbox if self.devbox else PodKind.pod)
        if self.command:
            pod.command = [CommandItem(item) for item in self.command]
        if self.ports:
            pod.ports = dict(self.ports)
        if self.tcp:
            pod.tcp = True
        if self.ssh:
            pod.ssh = True
        if self.health_check_path:
            pod.health_check = HealthCheck(path=self.health_check_path)
            if self.health_check_port:
                pod.health_check.port = self.health_check_port
        disks = list(self.disks)
        if self.devbox and self.root_disk_bytes is not None:
            disks.insert(
                0,
                DiskMountSpec(
                    name=self.name, size_bytes=self.root_disk_bytes, mount_path=DISK_ROOT_MOUNT_PATH
                ),
            )
        preemptible = self.preemptible
        if preemptible is None:
            preemptible = not self.devbox
        readiness: dict[str, str | float | None] = {
            "readiness_path": self.checkpoint_readiness_path,
            "readiness_port": self.checkpoint_readiness_port,
            "readiness_timeout_seconds": self.checkpoint_readiness_timeout_seconds,
            "readiness_interval_seconds": self.checkpoint_readiness_interval_seconds,
        }
        checkpoint = (
            CheckpointSpec.model_validate(
                {name: value for name, value in readiness.items() if value is not None}
            )
            if self.checkpoint_enabled
            else None
        )
        return container_workload_spec(
            self,
            label="devbox" if self.devbox else "pod",
            pod=pod,
            source_sha256=source_sha256,
            image=image,
            keep_warm=self.keep_warm,
            preemptible=preemptible,
            block_network=self.block_network,
            allow_list=self.allow_list,
            disks=disks,
            checkpoint=checkpoint,
        )

    def prepare(
        self, *, workspace: str | None = None, source_root: str | Path | None = None
    ) -> str:
        """Upload the working tree and return the id of the release that runs this pod."""
        from lazycloud.session.deployment import prepare_release

        client = self._client(workspace)
        try:
            release = prepare_release(
                self,
                client=client.api,
                workspace=client.workspace,
                source_root=source_root,
                terminal=self.terminal,
            )
        except SdkError as exc:
            raise PodOperationError(str(exc)) from exc
        self.stub_id = str(release.id)
        return self.stub_id

    def create(
        self,
        command: list[str] | None = None,
        *,
        stub_id: str | None = None,
        workspace: str | None = None,
        timeout_seconds: int | None = None,
    ) -> PodInstance:
        """Start a container of this pod outside its deployment's count."""
        refuse_on_import("starting a pod")
        selected_stub_id = stub_id or self.stub_id or self.prepare(workspace=workspace)
        return start_instance(
            self._client(workspace),
            selected_stub_id,
            command=command,
            timeout_seconds=self.keep_warm if timeout_seconds is None else timeout_seconds,
        )

    def run(
        self,
        *command: str,
        workspace: str | None = None,
        timeout_seconds: int | None = None,
    ) -> PodInstance:
        return self.create(
            list(command) or None,
            workspace=workspace,
            timeout_seconds=timeout_seconds,
        )

    def shell(
        self,
        *,
        workspace: str | None = None,
        container_id: str | None = None,
        sync_dir: str | None = None,
    ) -> ShellSession:
        from lazycloud.abstractions.shell import Shell

        shell = Shell(client=self._client(workspace))
        if container_id:
            return shell.create_existing(container_id, sync_dir=sync_dir)
        return shell.create_standalone(
            self.stub_id or self.prepare(workspace=workspace), sync_dir=sync_dir
        )

    def deploy(
        self,
        *,
        workspace: str | None = None,
        source_root: str | Path | None = None,
    ) -> Deployment:
        """Deploy this pod into its app without touching the app's other workloads."""
        from lazycloud.session.deployment import deploy_functions

        client = self._client(workspace)
        try:
            deployment = deploy_functions(
                [AppFunctions(app=self._app_slug, functions=(self,))],
                client=client.api,
                workspace=client.workspace,
                source_root=source_root,
                terminal=self.terminal,
            )[0]
        except SdkError as exc:
            raise PodOperationError(str(exc)) from exc
        release = next(item for item in deployment.releases if item.name == self.name)
        self.stub_id = str(release.id)
        return deployment

    def pause(self, *, version: int | None = None, workspace: str | None = None) -> Workload:
        """Stop the deployed pod; `version` must be its active version."""
        return self._deployments("stop", version, workspace)

    def resume(self, *, version: int | None = None, workspace: str | None = None) -> Workload:
        """Start the deployed pod again, making `version` active first when given."""
        return self._deployments("start", version, workspace)

    def scale(
        self, containers: int, *, version: int | None = None, workspace: str | None = None
    ) -> Workload:
        """Hold the deployed pod at `containers` containers until the next scale."""
        return self._deployments("scale", version, workspace, containers)

    def delete(self, *, version: int | None = None, workspace: str | None = None) -> None:
        """Delete the deployed pod and every version of it."""
        self._deployments("delete", version, workspace)

    def _deployments(
        self, action: str, version: int | None, workspace: str | None, *args: int
    ) -> Workload:
        from lazycloud.session.deployment import DeploymentClient

        client = self._client(workspace)
        deployments = DeploymentClient(workspace=client.workspace, client=client.api)
        reference = f"{self.name}-v{version}" if version is not None else self.name
        operation: Callable[..., Workload] = getattr(deployments, action)
        try:
            return operation(reference, *args, app=self._app_slug)
        except SdkError as exc:
            raise PodOperationError(str(exc)) from exc

    def _client(self, workspace: str | None) -> WorkloadsClient:
        selected = workspace or self.workspace
        if self.client is None or (selected is not None and selected != self.client.workspace):
            self.client = workloads_client(resolve_control_client_config(workspace=selected))
        return self.client


def start_instance(
    client: WorkloadsClient,
    release_id: str,
    *,
    command: Sequence[str] | None = None,
    timeout_seconds: int | None = None,
) -> PodInstance:
    """Start one container of a pod's release; unset options are the release's own."""
    fields: dict[str, Any] = {"release_id": release_id}
    if command:
        fields["command"] = list(command)
    if timeout_seconds is not None:
        fields["timeout_seconds"] = timeout_seconds
    try:
        instance = client.create_instance(CreateInstanceRequest.model_validate(fields))
    except (SdkError, ValidationError) as exc:
        raise PodOperationError(str(exc)) from exc
    return PodInstance(
        container_id=str(instance.id),
        stub_id=str(instance.release_id),
        url=instance.url or "",
        timeout_seconds=instance.timeout_seconds,
        expires_at=instance.expires_at,
        _client=client,
    )


def container_workload_spec(
    owner: Any,
    *,
    label: str,
    pod: PodSpec,
    source_sha256: str,
    image: ImageBuildResult,
    keep_warm: int | None,
    preemptible: bool,
    block_network: bool,
    allow_list: list[str] | None,
    disks: list[DiskMountSpec] | None = None,
    checkpoint: CheckpointSpec | None = None,
) -> WorkloadSpec:
    from lazycloud.abstractions.function import base_workload_spec, validated_workload_spec

    if block_network:
        pod.block_network = True
    if allow_list is not None:
        pod.allow_list = [AllowListItem(item) for item in allow_list]
    spec = base_workload_spec(
        owner,
        kind=WorkloadKind.sandbox if pod.kind is PodKind.sandbox else WorkloadKind.pod,
        source_sha256=source_sha256,
        image=image,
        preemptible=preemptible,
    )
    spec["authorized"] = bool(owner.authorized)
    spec["pod"] = pod
    if keep_warm is not None:
        spec["keep_warm_seconds"] = keep_warm
    if disks:
        spec["disks"] = disks
    if checkpoint is not None:
        spec["checkpoint"] = checkpoint
    return validated_workload_spec(
        spec, label=f"{label} {owner.resource_name}", error=PodOperationError
    )


__all__ = [
    "Container",
    "ContainerAttachment",
    "Pod",
    "PodInstance",
    "PodOperationError",
    "attach_container",
    "start_instance",
]
