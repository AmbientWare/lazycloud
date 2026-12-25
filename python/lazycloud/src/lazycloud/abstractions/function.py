from __future__ import annotations

from collections.abc import Callable, Iterator, Mapping, Sequence
from dataclasses import dataclass, field
from functools import update_wrapper
from pathlib import Path
from typing import (
    TYPE_CHECKING,
    Any,
    Generic,
    ParamSpec,
    TypeVar,
    overload,
)
from uuid import UUID

from pydantic import ValidationError

from lazycloud._invocation import encode_arguments, prepare_arguments, serialize_result
from lazycloud._shared.autoscaling import Autoscaler
from lazycloud._shared.callables import result_reader
from lazycloud._shared.callbacks import normalize_callback_url
from lazycloud._shared.deployment_records import (
    DEFAULT_CPU,
    DEFAULT_FUNCTION_AUTHORIZED,
    DEFAULT_FUNCTION_MEMORY,
    DEFAULT_FUNCTION_RETRIES,
    DEFAULT_FUNCTION_TIMEOUT_SECONDS,
    DEFAULT_WORKLOAD_PREEMPTIBLE,
    CpuRequest,
    MemoryRequest,
    RequestAndLimit,
)
from lazycloud._shared.deployments import DeploymentKind
from lazycloud._shared.gpu import gpu_preference
from lazycloud._shared.resources import parse_memory_mib
from lazycloud._shared.tasks import RetryPolicy, TaskPolicy
from lazycloud.abstractions.image import ImageBuildResult
from lazycloud.abstractions.metadata import (
    LifecycleHookInput,
    RetryPolicyInput,
    SchemaInput,
    WorkloadOptions,
    lifecycle_hooks,
    retry_policy_config,
    retry_policy_spec,
)
from lazycloud.abstractions.volume import VolumeExport, VolumeMount
from lazycloud.aio import to_thread
from lazycloud.control import api_client, require_workspace, resolve_control_client_config
from lazycloud.env import called_on_import, is_local
from lazycloud.exceptions import (
    FunctionOperationError,
    SdkError,
)
from lazycloud.references import dotted_reference, module_source

if TYPE_CHECKING:
    from lazycloud.abstractions.shell import ShellSession
    from lazycloud.clients.api import ApiClient
    from lazycloud.contracts.api import (
        ClientContract,
        Deployment,
        Preview,
        TaskInput,
        WorkloadSpec,
    )
    from lazycloud.programs import WorkloadSource
    from lazycloud.session.calls import FunctionCaller
    from lazycloud.session.task import FunctionCall
    from lazycloud.terminal import Terminal


P = ParamSpec("P")
R = TypeVar("R")


class _Unset:
    pass


_UNSET = _Unset()


class HandlerCallable(Generic[P, R]):
    func: Callable[P, R]
    name: str | None
    inputs: SchemaInput
    outputs: SchemaInput

    @property
    def resource_name(self) -> str:
        return self.name or self.func.__name__

    def local(self, *args: P.args, **kwargs: P.kwargs) -> R:
        if self.inputs is None:
            return serialize_result(self.func, self.func(*args, **kwargs), self.outputs)
        return self.invoke_arguments(args, kwargs)

    def invoke_arguments(self, args: tuple[Any, ...], kwargs: dict[str, Any]) -> R:
        prepared_args, prepared_kwargs = prepare_arguments(self.func, args, kwargs, self.inputs)
        return serialize_result(
            self.func, self.func(*prepared_args, **prepared_kwargs), self.outputs
        )


@dataclass
class Function(HandlerCallable[P, R], WorkloadOptions):
    func: Callable[P, R]
    _app_slug: str
    name: str | None = None
    cpu: CpuRequest | None = DEFAULT_CPU
    memory: MemoryRequest | None = DEFAULT_FUNCTION_MEMORY
    timeout_seconds: int | None = DEFAULT_FUNCTION_TIMEOUT_SECONDS
    concurrency: int = 1
    in_process: bool = False
    cron: str | None = None
    keep_warm: int | None = None
    max_pending_tasks: int | None = None
    autoscaler: Autoscaler | Mapping[str, Any] | None = None
    retries: int | None = None
    retry_policy: RetryPolicyInput = None
    retry_delay_seconds: float | None = None
    callback_url: str | None = None
    authorized: bool | None = DEFAULT_FUNCTION_AUTHORIZED
    on_start: LifecycleHookInput = None
    on_running: LifecycleHookInput = None
    on_success: LifecycleHookInput = None
    on_error: LifecycleHookInput = None
    on_retry: LifecycleHookInput = None
    on_failure: LifecycleHookInput = None
    on_finish: LifecycleHookInput = None
    task_policy: TaskPolicy | None = None
    inputs: SchemaInput = None
    outputs: SchemaInput = None
    preemptible: bool = DEFAULT_WORKLOAD_PREEMPTIBLE
    client: ApiClient | None = field(default=None, init=False, repr=False)
    workspace: str | None = field(default=None, init=False)
    _terminal: Terminal | _Unset | None = field(default=_UNSET, init=False, repr=False)
    _release: tuple[str, UUID] | None = field(default=None, init=False, repr=False)

    @property
    def kind(self) -> DeploymentKind:
        return DeploymentKind.Function

    def __post_init__(self) -> None:
        update_wrapper(self, self.func)
        if self.task_policy is not None:
            self.task_policy = TaskPolicy.model_validate(self.task_policy)
        WorkloadOptions.__post_init__(self)

    @property
    def terminal(self) -> Terminal | None:
        """Where calls print progress and output, or None; on by default outside containers."""
        if isinstance(self._terminal, _Unset):
            from lazycloud.terminal import Terminal

            self._terminal = Terminal(default_enabled=is_local())
        return self._terminal

    @terminal.setter
    def terminal(self, value: Terminal | None) -> None:
        self._terminal = value

    def __call__(self, *args: P.args, **kwargs: P.kwargs) -> R:
        return self.local(*args, **kwargs)

    def handler_reference(self) -> str:
        return dotted_reference(self.func)

    def source(self, root: Path) -> WorkloadSource:
        return module_source(self.handler_reference(), root)

    def client_contract(self) -> ClientContract | None:
        from lazycloud.client_contracts import build_client_contract

        return build_client_contract(
            self.func, kind=self.kind, inputs=self.inputs, outputs=self.outputs
        )

    def workload_spec(self, *, source_sha256: str, image: ImageBuildResult) -> WorkloadSpec:
        spec = base_workload_spec(self, kind="function", source_sha256=source_sha256, image=image)
        spec["runtime"] = "python"
        spec["handler"] = self.handler_reference()
        spec["retry_policy"] = retry_policy_spec(self._retry_policy())
        spec["concurrency"] = self.concurrency
        timeout_seconds = self._effective_timeout_seconds()
        if timeout_seconds is not None:
            spec["timeout_seconds"] = timeout_seconds
        if self.keep_warm is not None:
            spec["keep_warm_seconds"] = self.keep_warm
        if self.autoscaler is not None:
            spec["autoscaler"] = autoscaler_spec(self.autoscaler)
        if self.max_pending_tasks is not None:
            spec["max_pending_tasks"] = self.max_pending_tasks
        if self.cron:
            spec["cron"] = self.cron
        if self.in_process:
            spec["in_process"] = True
        if self.authorized is False:
            spec["authorized"] = False
        hooks = lifecycle_hooks(self)
        if hooks:
            spec["lifecycle_hooks"] = hooks
        contract = self.client_contract()
        if contract is not None:
            spec["client_contract"] = contract.model_dump(mode="json", exclude_unset=True)
        return validated_workload_spec(
            spec, label=f"function {self.resource_name}", error=FunctionOperationError
        )

    def prepare(
        self,
        *,
        workspace: str | None = None,
        source_root: str | Path | None = None,
    ) -> str:
        """Upload the working tree and return the id of the release that runs it.

        Calls from this process run on that release until it is prepared again.
        """
        from lazycloud.session.deployment import prepare_release

        client, selected_workspace = self._session(workspace)
        release = prepare_release(
            self,
            client=client,
            workspace=selected_workspace,
            source_root=source_root,
            terminal=self.terminal,
        )
        self._release = (selected_workspace, release.id)
        return str(release.id)

    def deploy(
        self,
        *,
        workspace: str | None = None,
        source_root: str | Path | None = None,
    ) -> Deployment:
        """Deploy this function into its app without touching the app's other functions."""
        from lazycloud.programs import AppFunctions
        from lazycloud.session.deployment import deploy_functions

        client, selected_workspace = self._session(workspace)
        return deploy_functions(
            [AppFunctions(app=self._app_slug, functions=(self,))],
            client=client,
            workspace=selected_workspace,
            source_root=source_root,
            terminal=self.terminal,
        )[0]

    def serve(
        self, *, timeout: int = 0, workspace: str | None = None, sync_dir: str | None = None
    ) -> Preview:
        """Run a preview container that follows the working tree until Ctrl+C.

        `.remote()`, `.spawn()`, `.map()` and `lazycloud run` from this machine
        go to the preview while it runs.
        """
        from lazycloud.abstractions.serve import serve_workload

        return serve_workload(
            self,
            timeout=timeout,
            sync_dir=sync_dir,
            workspace=workspace or self.workspace,
            terminal=self.terminal,
        )

    def shell(
        self,
        *,
        workspace: str | None = None,
        container_id: str | None = None,
        sync_dir: str | None = None,
    ) -> ShellSession:
        """Open a shell container of this function's working-tree release, or `container_id`."""
        from lazycloud.abstractions.shell import Shell

        shell = Shell(workspace=workspace or self.workspace)
        if container_id:
            return shell.create_existing(container_id, sync_dir=sync_dir)
        return shell.create_standalone(self.prepare(workspace=workspace), sync_dir=sync_dir)

    def remote(self, *args: P.args, **kwargs: P.kwargs) -> R:
        """Run one task remotely, print its output as it arrives and return its value.

        From a laptop the call runs the working tree, which is uploaded on the
        first call. A failed task raises RemoteTaskError. A
        dropped connection resumes following the task; Ctrl-C, or a connection
        that cannot be restored, cancels it.
        """
        caller = self._caller()
        return caller.run(self._input(caller, args, kwargs))

    async def async_remote(self, *args: P.args, **kwargs: P.kwargs) -> R:
        return await to_thread(self.remote, *args, **kwargs)

    @overload
    def spawn(self, *args: P.args, **kwargs: P.kwargs) -> FunctionCall[R]: ...

    @overload
    def spawn(self, *args: Any, **kwargs: Any) -> FunctionCall[R]: ...

    def spawn(self, *args: Any, **kwargs: Any) -> FunctionCall[R]:
        """Submit one task and return its call without waiting for it.

        The task is detached: Ctrl-C while waiting on the call leaves it running,
        unlike `.remote()` and `.map()`. Ctrl-C during the submit cancels it.
        """
        caller = self._caller()
        return caller.spawn([self._input(caller, args, kwargs)])[0]

    @overload
    async def async_spawn(self, *args: P.args, **kwargs: P.kwargs) -> FunctionCall[R]: ...

    @overload
    async def async_spawn(self, *args: Any, **kwargs: Any) -> FunctionCall[R]: ...

    async def async_spawn(self, *args: Any, **kwargs: Any) -> FunctionCall[R]:
        return await to_thread(self.spawn, *args, **kwargs)

    def spawn_map(self, inputs: Sequence[Any]) -> list[FunctionCall[R]]:
        """Submit one task per input, in batches, and return the calls in input order."""
        if not inputs:
            return []
        caller, calls = self._map_calls(inputs)
        return caller.spawn(calls)

    def map(self, inputs: Sequence[Any]) -> Iterator[R | None]:
        """Yield each input's value in input order; a failed task yields None.

        Ctrl-C while waiting cancels the tasks whose values were not yielded.
        """
        if not inputs:
            return
        caller, calls = self._map_calls(inputs)
        yield from caller.map(calls)

    def _map_calls(self, inputs: Sequence[Any]) -> tuple[FunctionCaller[R], list[TaskInput]]:
        from lazycloud.session.calls import map_arguments

        caller = self._caller()
        return caller, [self._input(caller, map_arguments(value), {}) for value in inputs]

    def _read_result(self, value: Any) -> R:
        if self.outputs is not None:
            return value
        return result_reader(self.func)(value)

    def _input(
        self, caller: FunctionCaller[R], args: tuple[Any, ...], kwargs: Mapping[str, Any]
    ) -> TaskInput:
        encoded_args, encoded_kwargs = encode_arguments(self.func, args, kwargs, self.inputs)
        return caller.input(encoded_args, encoded_kwargs)

    def _caller(self) -> FunctionCaller[R]:
        from lazycloud.session.calls import FunctionCaller

        if called_on_import():
            msg = "remote function invocation is unavailable while importing user code"
            raise FunctionOperationError(msg)
        client, workspace = self._session()
        if is_local():
            self._preview(workspace, client)
        return FunctionCaller(
            client,
            workspace,
            self._app_slug,
            self.resource_name,
            read=self._read_result,
            release_id=self._release_id(workspace) if is_local() else None,
            terminal=self.terminal,
        )

    def _release_id(self, workspace: str) -> UUID:
        preview = self._preview(workspace)
        if preview is not None:
            return preview
        if self._release is None or self._release[0] != workspace:
            self.prepare(workspace=workspace)
        assert self._release is not None
        return self._release[1]

    def _preview(self, workspace: str, client: ApiClient | None = None) -> UUID | None:
        from lazycloud.abstractions.serve import read_serve_preview

        record = read_serve_preview(
            kind="function",
            name=self.resource_name,
            app=self._app_slug,
            workspace=workspace,
            endpoint=self._session(workspace)[0].endpoint,
            client=client,
        )
        return UUID(record.preview_id) if record is not None else None

    def _session(self, workspace: str | None = None) -> tuple[ApiClient, str]:
        config = resolve_control_client_config(workspace=workspace or self.workspace)
        if self.client is None:
            self.client = api_client(config)
        return self.client, require_workspace(config)

    def _retry_policy(self) -> RetryPolicy:
        policy = retry_policy_config(
            self.retry_policy,
            retries=self.retries,
            retry_delay_seconds=self.retry_delay_seconds,
            default_retries=DEFAULT_FUNCTION_RETRIES,
        )
        return policy if policy is not None else RetryPolicy(max_attempts=1)

    def _effective_timeout_seconds(self) -> int | None:
        if self.task_policy is not None and self.task_policy.timeout_seconds is not None:
            return self.task_policy.timeout_seconds
        return self.timeout_seconds


def _volume_spec(volume: VolumeMount) -> dict[str, Any]:
    spec: dict[str, Any] = {
        "name": volume.name,
        "mount_path": volume.mount_path,
        "read_only": volume.read_only,
    }
    if volume.config is not None:
        spec["cloud_bucket"] = volume.config
    return spec


def _memory_mib(value: str | int) -> int:
    mib = parse_memory_mib(value)
    if mib is None:
        msg = "memory needs a size such as 512Mi"
        raise FunctionOperationError(msg)
    return mib


def placement_fields(owner: Any, *, preemptible: bool | None = None) -> dict[str, Any]:
    placement: dict[str, Any] = {}
    if owner.machine:
        placement["machine"] = owner.machine
    if owner.region is not None:
        placement["region"] = owner.region
    if owner.availability_zone:
        placement["availability_zone"] = owner.availability_zone
    if not (owner.preemptible if preemptible is None else preemptible):
        placement["preemptible"] = False
    return placement


def autoscaler_spec(value: Autoscaler | Mapping[str, Any]) -> dict[str, Any]:
    return Autoscaler.model_validate(value).model_dump(
        include={"min_containers", "max_containers", "tasks_per_container"}
    )


def base_workload_spec(
    owner: Any,
    *,
    kind: str,
    source_sha256: str,
    image: ImageBuildResult,
    preemptible: bool | None = None,
) -> dict[str, Any]:
    spec: dict[str, Any] = {
        "kind": kind,
        "name": owner.resource_name,
        "source": {"sha256": source_sha256},
        "image": image.spec_fields(),
        "resources": _resources(owner.cpu, owner.memory, owner.disk),
    }
    gpu = gpu_preference(owner.gpu)
    if gpu:
        spec["resources"]["gpu"] = list(gpu)
    if owner.gpu_count:
        spec["resources"]["gpu_count"] = owner.gpu_count
    if owner.env:
        spec["environment"] = dict(owner.env)
    if owner.metadata:
        spec["metadata"] = dict(owner.metadata)
    if owner.secrets:
        spec["secrets"] = list(dict.fromkeys(owner.secrets))
    if owner.volumes:
        spec["volumes"] = [_volume_spec(volume) for volume in owner.volumes]
    if owner.docker_enabled:
        spec["docker_enabled"] = True
    callback_url = normalize_callback_url(getattr(owner, "callback_url", None))
    if callback_url is not None:
        spec["callback_url"] = callback_url
    placement = placement_fields(owner, preemptible=preemptible)
    if placement:
        spec["placement"] = placement
    return spec


def validated_workload_spec(
    spec: dict[str, Any], *, label: str, error: type[SdkError]
) -> WorkloadSpec:
    from lazycloud.contracts.api import WorkloadSpec

    try:
        return WorkloadSpec.model_validate(spec)
    except ValidationError as exc:
        raise error(f"{label} has invalid options: {exc}") from exc


def _resources(
    cpu: CpuRequest | None, memory: MemoryRequest | None, disk: str | None
) -> dict[str, int]:
    cores = RequestAndLimit.parse(DEFAULT_CPU if cpu is None else cpu)
    mebibytes = RequestAndLimit.parse(DEFAULT_FUNCTION_MEMORY if memory is None else memory)
    resources = {
        "cpu_millis": round(float(cores.request) * 1000),
        "memory_mib": _memory_mib(mebibytes.request),
    }
    if cores.limit is not None:
        resources["cpu_limit_millis"] = round(float(cores.limit) * 1000)
    if mebibytes.limit is not None:
        resources["memory_limit_mib"] = _memory_mib(mebibytes.limit)
    disk_mib = parse_memory_mib(disk)
    if disk_mib is not None:
        resources["disk_mib"] = disk_mib
    return resources


__all__ = [
    "Function",
    "HandlerCallable",
    "VolumeExport",
]
