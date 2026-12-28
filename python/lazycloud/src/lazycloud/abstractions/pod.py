from __future__ import annotations

from collections.abc import Callable, Iterable, Iterator, Mapping, Sequence
from dataclasses import dataclass, field
from datetime import datetime
from typing import TYPE_CHECKING, Any, TypeVar

from pydantic import ValidationError

from lazycloud._shared.commands import command_words
from lazycloud._shared.deployment_records import DEFAULT_POD_CPU
from lazycloud._shared.deployments import DeploymentKind, workload_label
from lazycloud._shared.disks import DISK_ROOT_MOUNT_PATH, validate_disk_name
from lazycloud.abstractions.deployable import Deployable, Preparable
from lazycloud.abstractions.disk import Disk, disk_mounts
from lazycloud.abstractions.metadata import OptionsDefinition, WorkloadOptions
from lazycloud.control import WorkspaceObject
from lazycloud.env import refuse_on_import
from lazycloud.exceptions import ProgramError, SdkError

if TYPE_CHECKING:
    from lazycloud.abstractions.image import BuiltImage
    from lazycloud.clients.api import ApiClient
    from lazycloud.clients.workloads import WorkloadsClient
    from lazycloud.contracts.api import DiskMountSpec, WorkloadSpec
    from lazycloud.results import ContainerInfo, WorkloadInfo
    from lazycloud.session.deployment import Workloads
    from lazycloud.terminal import Terminal


@dataclass(frozen=True, slots=True)
class Checkpoint:
    """Starts a pod from the memory of one that answered `readiness_path`.

    The path is requested on `readiness_port` every `readiness_interval` seconds,
    for at most `readiness_timeout`.
    """

    readiness_path: str | None = None
    readiness_port: int | None = None
    readiness_timeout: int | None = None
    readiness_interval: float | None = None

    def __post_init__(self) -> None:
        if not (self.readiness_path or "").startswith("/") or not self.readiness_port:
            raise ValueError("a checkpoint needs an absolute readiness_path and a readiness_port")

    def _spec(self) -> dict[str, Any]:
        fields: dict[str, Any] = {
            "readiness_path": self.readiness_path,
            "readiness_port": self.readiness_port,
            "readiness_timeout_seconds": self.readiness_timeout,
            "readiness_interval_seconds": self.readiness_interval,
        }
        return {name: value for name, value in fields.items() if value is not None}


@dataclass(frozen=True, slots=True)
class HealthCheck:
    """The request a pod's container answers before traffic reaches it.

    It goes to the pod's first port unless `port` names another.
    """

    path: str
    port: int | None = None

    def __post_init__(self) -> None:
        if not self.path.startswith("/"):
            raise ValueError("a health check's path must be absolute")


@dataclass(slots=True)
class Container(WorkspaceObject["WorkloadsClient"]):
    """A container by its id."""

    id: str
    workspace: str | None = None

    def info(self) -> ContainerInfo:
        """The container as the platform has it now."""
        client = self._client
        return client.api.get_container(client.workspace, self.id)

    def attach(self, *, sync_dir: str | None = None) -> ContainerInfo:
        """Print the container's output until it stops, and return how it ended.

        `sync_dir` is a local folder copied into it and kept up to date meanwhile.
        """
        from lazycloud.terminal import Terminal

        terminal = Terminal()
        return attach_container(
            self._client, self.id, write=terminal.write, terminal=terminal, sync_dir=sync_dir
        )

    def shell(self, *, sync_dir: str | None = None) -> int:
        """Open a shell in the container and return its exit status.

        `sync_dir` is a local folder copied into it and kept up to date meanwhile.
        """
        from lazycloud.abstractions.shell import shell_of_container

        return shell_of_container(self._client, self.id, sync_dir=sync_dir)

    def stop(self) -> None:
        """Stop the container."""
        client = self._client
        client.api.stop_container(client.workspace, self.id)

    def _connect(self, client: ApiClient, workspace: str) -> WorkloadsClient:
        from lazycloud.clients.workloads import WorkloadsClient

        return WorkloadsClient(client, workspace)


@dataclass(slots=True)
class PodInstance(Container):
    """A container of a pod started apart from its deployment, as `Pod.create` returns it."""

    release_id: str = field(default="", kw_only=True)
    url: str = field(default="", kw_only=True)
    expires_at: datetime | None = field(default=None, kw_only=True)
    """When it stops if nothing is connected to it."""


@dataclass(kw_only=True, eq=False)
class ContainerOptions(WorkloadOptions):
    command: str | Iterable[str] = ()
    keep_warm: int | None = None
    authorized: bool = False
    block_network: bool = False
    allow_list: Iterable[str] | None = None

    def __post_init__(self) -> None:
        super().__post_init__()
        self.command = command_words(self.command)
        if self.allow_list is not None:
            self.allow_list = tuple(self.allow_list)


ContainerOptionsT = TypeVar("ContainerOptionsT", bound=ContainerOptions)


class ContainerDefinition(OptionsDefinition[ContainerOptionsT]):
    def container_spec(
        self,
        pod: Mapping[str, Any],
        *,
        source_sha256: str,
        image: BuiltImage,
        disks: Sequence[DiskMountSpec] = (),
        checkpoint: Checkpoint | None = None,
    ) -> WorkloadSpec:
        options = self.options
        network: dict[str, Any] = {}
        if options.block_network:
            network["block_network"] = True
        if options.allow_list is not None:
            network["allow_list"] = options.allow_list
        return self._spec(
            source_sha256=source_sha256,
            image=image,
            pod={**pod, **network},
            authorized=options.authorized,
            keep_warm_seconds=options.keep_warm,
            disks=list(disks) or None,
            checkpoint=checkpoint._spec() if checkpoint is not None else None,
        )


@dataclass(kw_only=True, eq=False)
class Pod(Preparable, Deployable, ContainerOptions):
    """A container that runs your own command, as `App.pod` or `App.devbox` registers it."""

    cpu: float = DEFAULT_POD_CPU
    ports: Mapping[str, int] = field(default_factory=dict[str, int])
    disks: Iterable[Disk] = ()
    checkpoint: Checkpoint | None = None
    health_check: HealthCheck | None = None
    tcp: bool = False
    ssh: bool = False
    _devbox: bool = field(default=False, repr=False)
    _root_disk_bytes: int | None = field(default=None, repr=False)

    def __post_init__(self) -> None:
        super().__post_init__()
        self.ports = dict(self.ports)
        self.disks = tuple(self.disks)
        disk_mounts(self.disks)
        if self._devbox:
            validate_disk_name(self.name)
        self._definition = PodDefinition(self)

    def create(
        self,
        command: str | Iterable[str] = (),
        *,
        keep_warm: int | None = None,
        release_id: str | None = None,
    ) -> PodInstance:
        """Start one container of this pod apart from its deployment.

        It runs `release_id`, or else the working tree. `command` and `keep_warm` replace
        the pod's own; a `keep_warm` of -1 keeps it until it is stopped.
        """
        from lazycloud._shared.options import option_problems
        from lazycloud.contracts.api import CreateInstanceRequest

        refuse_on_import("starting a pod")
        if self._devbox:
            raise ProgramError(
                f"devbox {self._app}.{self.name} runs one container: "
                "deploy it, then use start and stop"
            )
        release = release_id or self._working_release()
        fields: dict[str, Any] = {"release_id": release}
        if words := command_words(command):
            fields["command"] = words
        if keep_warm is not None:
            fields["keep_warm_seconds"] = keep_warm
        try:
            request = CreateInstanceRequest.model_validate(fields)
        except ValidationError as exc:
            raise ValueError(option_problems(exc)) from exc
        client = self._client
        instance = client.create_instance(request)
        return PodInstance(
            instance.id,
            workspace=client.workspace,
            release_id=instance.release_id,
            url=instance.url or "",
            expires_at=instance.expires_at,
            _connected=client,
        )

    def start(self, version: int | None = None) -> WorkloadInfo:
        """Start the stopped pod again, making `version` its active one when given."""
        reference = self.name if version is None else f"{self.name}-v{version}"
        return self._deployed.start(reference)

    def stop(self) -> WorkloadInfo:
        """Stop the deployed pod."""
        return self._deployed.stop(self.name)

    def scale(self, containers: int) -> WorkloadInfo:
        """Hold the deployed pod at `containers` containers until the next scale."""
        return self._deployed.scale(self.name, containers)

    def delete(self) -> WorkloadInfo:
        """Delete the deployed pod and every version of it."""
        return self._deployed.delete(self.name)

    @property
    def _client(self) -> WorkloadsClient:
        from lazycloud.clients.workloads import WorkloadsClient

        return WorkloadsClient(*self._connection.session(self._workspace))

    @property
    def _deployed(self) -> Workloads:
        from lazycloud.session.deployment import Workloads

        return Workloads(self._app, workspace=self._workspace)


class PodDefinition(ContainerDefinition[Pod]):
    kind = DeploymentKind.pod

    @property
    def label(self) -> str:
        return (
            workload_label("devbox", self.resource_name) if self.options._devbox else super().label
        )

    def workload_spec(self, *, source_sha256: str, image: BuiltImage) -> WorkloadSpec:
        from lazycloud.contracts.api import DiskMountSpec, PodKind

        options = self.options
        fields: dict[str, Any] = {
            "command": options.command,
            "ports": options.ports,
            "tcp": options.tcp,
            "ssh": options.ssh,
        }
        pod: dict[str, Any] = {name: value for name, value in fields.items() if value}
        if (check := options.health_check) is not None:
            pod["health_check"] = {"path": check.path} | (
                {"port": check.port} if check.port else {}
            )
        disks = disk_mounts(options.disks)
        if options._root_disk_bytes is not None:
            root = DiskMountSpec(
                name=options.name,
                size_bytes=options._root_disk_bytes,
                mount_path=DISK_ROOT_MOUNT_PATH,
            )
            disks.insert(0, root)
        kind = PodKind.devbox if options._devbox else PodKind.pod
        return self.container_spec(
            {"kind": kind, **pod},
            source_sha256=source_sha256,
            image=image,
            disks=disks,
            checkpoint=options.checkpoint,
        )


def attach_container(
    client: WorkloadsClient,
    container_id: str,
    *,
    write: Callable[[str], None],
    terminal: Terminal,
    sync_dir: str | None = None,
) -> ContainerInfo:
    from lazycloud.abstractions.workspace_sync import ContainerWorkspaceSyncer
    from lazycloud.contracts.api import ContainerState

    container = client.api.get_container(client.workspace, container_id)
    syncer = None
    if sync_dir:
        syncer = ContainerWorkspaceSyncer(
            container_id=container_id, local_dir=sync_dir, client=client, terminal=terminal
        )
        syncer.sync_once()
        syncer.start()
    try:
        for line in _output_lines(client, container):
            write(line)
    finally:
        if syncer is not None:
            syncer.stop()
    finished = client.api.get_container(client.workspace, container_id)
    if finished.state is not ContainerState.stopped:
        raise SdkError(
            f"the output of container {container_id} ended while it is {finished.state.value}"
        )
    if syncer is not None:
        syncer.raise_if_failed()
    return finished


def _output_lines(client: WorkloadsClient, container: ContainerInfo) -> Iterator[str]:
    from lazycloud.session.logs import resumed_stream

    for entry in resumed_stream(
        lambda after, tail: client.api.stream_output(
            client.workspace, container, after=after, tail=tail, follow=True
        )
    ):
        yield entry.data if entry.data.endswith("\n") else f"{entry.data}\n"


__all__ = [
    "Checkpoint",
    "Container",
    "ContainerDefinition",
    "ContainerOptions",
    "HealthCheck",
    "Pod",
    "PodInstance",
    "attach_container",
]
