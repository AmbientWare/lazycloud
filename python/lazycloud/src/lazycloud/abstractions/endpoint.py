from __future__ import annotations

import inspect
from collections.abc import Awaitable, Callable, Iterable, Mapping
from dataclasses import dataclass, field
from functools import cached_property, update_wrapper
from pathlib import Path
from typing import (
    TYPE_CHECKING,
    Any,
    ClassVar,
    Generic,
    ParamSpec,
    Protocol,
    TypeAlias,
    TypeVar,
)

from lazycloud._invocation import encode_arguments, refuse_file_outputs
from lazycloud._shared.autoscaling import Autoscaler
from lazycloud._shared.deployment_records import (
    DEFAULT_CPU,
    DEFAULT_ENDPOINT_RETRIES,
    DEFAULT_HTTP_MEMORY,
    DEFAULT_WORKLOAD_PREEMPTIBLE,
    CpuRequest,
    MemoryRequest,
)
from lazycloud._shared.deployments import DeploymentKind
from lazycloud._shared.tasks import RetryPolicy
from lazycloud.abstractions.function import HandlerCallable
from lazycloud.abstractions.http_calls import (
    EndpointResponse,
    InvocationOptions,
    InvocationTargetName,
    call_body,
    http_workload_spec,
    request_method,
    resolve_url,
    send_request,
)
from lazycloud.abstractions.metadata import (
    LifecycleHookInput,
    RetryPolicyInput,
    SchemaInput,
    WorkloadOptions,
    retry_policy_config,
)
from lazycloud.env import is_local
from lazycloud.exceptions import FunctionOperationError
from lazycloud.programs import WorkloadDefinition, WorkloadSource
from lazycloud.references import dotted_reference, module_source

if TYPE_CHECKING:
    from lazycloud.abstractions.image import ImageBuildResult
    from lazycloud.abstractions.realtime import RealtimeApp
    from lazycloud.abstractions.shell import ShellSession
    from lazycloud.contracts.api import ClientContract, Deployment, Preview, WorkloadSpec
    from lazycloud.terminal import Terminal

P = ParamSpec("P")
R = TypeVar("R")

ASGIMessage: TypeAlias = dict[str, Any]
ASGIReceive: TypeAlias = Callable[[], Awaitable[ASGIMessage]]
ASGISend: TypeAlias = Callable[[ASGIMessage], Awaitable[None]]


POSITIONAL_KINDS = {
    inspect.Parameter.POSITIONAL_ONLY,
    inspect.Parameter.POSITIONAL_OR_KEYWORD,
}

ENDPOINT_DIRECT_CALL_ERROR = (
    "direct calls to endpoints are not supported outside worker containers; "
    "use .local(...) for local execution"
)


class EndpointOperationError(FunctionOperationError):
    pass


class _HttpDefinition(WorkloadDefinition, Protocol):
    terminal: Terminal | None


class HttpWorkload:
    http_kind: ClassVar[str]
    timeout_seconds: int | None
    authorized: bool | None
    terminal: Terminal | None

    def local(self, *args: Any, **kwargs: Any) -> Any:
        raise NotImplementedError

    def handler_reference(self) -> str:
        raise NotImplementedError

    def __call__(self, *args: Any, **kwargs: Any) -> Any:
        if not is_local():
            return self.local(*args, **kwargs)
        raise EndpointOperationError(ENDPOINT_DIRECT_CALL_ERROR)

    def source(self, root: Path) -> WorkloadSource:
        return module_source(self.handler_reference(), root)

    def deploy(
        self: _HttpDefinition,
        *,
        workspace: str | None = None,
        source_root: str | Path | None = None,
    ) -> Deployment:
        """Deploy this workload into its app without touching the app's other workloads."""
        return _deploy_http(self, workspace=workspace, source_root=source_root)

    def serve(self: _HttpDefinition, timeout: int = 0, *, sync_dir: str | None = None) -> Preview:
        """Run a preview container that follows the working tree until Ctrl+C."""
        from lazycloud.abstractions.serve import serve_workload

        return serve_workload(self, timeout=timeout, sync_dir=sync_dir, terminal=self.terminal)

    def shell(
        self: _HttpDefinition,
        *,
        workspace: str | None = None,
        container_id: str | None = None,
        sync_dir: str | None = None,
    ) -> ShellSession:
        """Open a shell container of this workload's working-tree release, or `container_id`."""
        return _shell_http(self, workspace=workspace, container_id=container_id, sync_dir=sync_dir)


@dataclass
class Endpoint(HandlerCallable[P, R], HttpWorkload, WorkloadOptions):
    http_kind: ClassVar[str] = "endpoint"
    func: Callable[P, R]
    _app_slug: str
    name: str | None = None
    route: str | None = None
    domain: str | None = None
    methods: list[str] = field(default_factory=list)
    cpu: CpuRequest | None = DEFAULT_CPU
    memory: MemoryRequest | None = DEFAULT_HTTP_MEMORY
    timeout_seconds: int | None = None
    retries: int | None = None
    retry_policy: RetryPolicyInput = None
    retry_delay_seconds: float | None = None
    workers: int | None = None
    concurrency: int | None = None
    keep_warm: int | None = None
    max_pending_tasks: int | None = None
    callback_url: str | None = None
    authorized: bool | None = True
    on_start: LifecycleHookInput = None
    on_stop: LifecycleHookInput = None
    autoscaler: Autoscaler | Mapping[str, Any] | None = None
    checkpoint_enabled: bool = False
    inputs: SchemaInput = None
    outputs: SchemaInput = None
    preemptible: bool = DEFAULT_WORKLOAD_PREEMPTIBLE
    terminal: Terminal | None = field(default=None, init=False, repr=False)

    @property
    def kind(self) -> DeploymentKind:
        return DeploymentKind.Endpoint

    def __post_init__(self) -> None:
        update_wrapper(self, self.func)
        self.methods = list(self.methods or ())
        WorkloadOptions.__post_init__(self)
        self._retry_policy()
        refuse_file_outputs(self.outputs)

    def _retry_policy(self) -> RetryPolicy:
        return retry_policy_config(
            self.retry_policy,
            retries=self.retries,
            retry_delay_seconds=self.retry_delay_seconds,
            default_retries=DEFAULT_ENDPOINT_RETRIES,
        )

    def workload_spec(self, *, source_sha256: str, image: ImageBuildResult) -> WorkloadSpec:
        return http_workload_spec(
            self,
            kind=self.http_kind,
            source_sha256=source_sha256,
            image=image,
            concurrency=self.concurrency,
            keep_warm=self.keep_warm,
            max_pending_tasks=self.max_pending_tasks,
            retry_policy=self._retry_policy(),
            route=self.route,
            methods=list(self.methods),
        )

    def request(self, *args: P.args, **kwargs: P.kwargs) -> EndpointResponse:
        """Call the running preview or the deployment with these arguments as JSON."""
        return self.target().request(*args, **kwargs)

    def target(
        self,
        target: InvocationTargetName = "auto",
        *,
        deployment_name: str | None = None,
        deployment_version: int | None = None,
    ) -> EndpointInvocation[P, R]:
        """Choose where `request` goes: a preview, the deployment, or a version."""
        return EndpointInvocation(
            owner=self,
            options=InvocationOptions(
                target=target,
                deployment_name=deployment_name,
                deployment_version=deployment_version,
            ),
        )

    def handler_reference(self) -> str:
        return dotted_reference(self.func)

    def client_contract(self) -> ClientContract:
        from lazycloud.client_contracts import build_client_contract

        return build_client_contract(
            self.func, kind=self.kind, inputs=self.inputs, outputs=self.outputs
        )


@dataclass(frozen=True)
class EndpointInvocation(Generic[P, R]):
    owner: Endpoint[P, R]
    options: InvocationOptions

    def request(self, *args: P.args, **kwargs: P.kwargs) -> EndpointResponse:
        owner = self.owner
        url, token, timeout = resolve_url(owner, kind="endpoint", options=self.options)
        encoded_args, encoded_kwargs = encode_arguments(owner.func, args, kwargs, owner.inputs)
        return send_request(
            url,
            method=request_method(owner.methods),
            json_body=call_body(encoded_args, encoded_kwargs),
            token=token,
            timeout_seconds=timeout,
        )


def _deploy_http(
    owner: _HttpDefinition, *, workspace: str | None, source_root: str | Path | None
) -> Deployment:
    from lazycloud.control import api_client, require_workspace, resolve_control_client_config
    from lazycloud.programs import AppFunctions
    from lazycloud.session.deployment import deploy_functions

    config = resolve_control_client_config(workspace=workspace, timeout_seconds=60)
    return deploy_functions(
        [AppFunctions(app=owner._app_slug, functions=(owner,))],
        client=api_client(config),
        workspace=require_workspace(config),
        source_root=source_root,
        terminal=owner.terminal,
    )[0]


def _shell_http(
    owner: _HttpDefinition,
    *,
    workspace: str | None,
    container_id: str | None,
    sync_dir: str | None,
) -> ShellSession:
    from lazycloud.abstractions.shell import Shell
    from lazycloud.control import api_client, require_workspace, resolve_control_client_config
    from lazycloud.session.deployment import prepare_release

    config = resolve_control_client_config(workspace=workspace, timeout_seconds=60)
    shell = Shell(workspace=workspace)
    if container_id:
        return shell.create_existing(container_id, sync_dir=sync_dir)
    release = prepare_release(
        owner,
        client=api_client(config),
        workspace=require_workspace(config),
        terminal=owner.terminal,
    )
    return shell.create_standalone(str(release.id), sync_dir=sync_dir)


@dataclass
class ASGI(HttpWorkload, WorkloadOptions):
    http_kind: ClassVar[str] = "web"
    app: Callable[..., Awaitable[Any]] | Callable[..., Any]
    _app_slug: str
    name: str = "asgi"
    domain: str | None = None
    cpu: CpuRequest | None = DEFAULT_CPU
    memory: MemoryRequest | None = DEFAULT_HTTP_MEMORY
    timeout_seconds: int | None = None
    workers: int | None = None
    concurrency: int | None = None
    keep_warm: int | None = None
    max_pending_tasks: int | None = None
    authorized: bool | None = True
    callback_url: str | None = None
    on_start: LifecycleHookInput = None
    on_stop: LifecycleHookInput = None
    autoscaler: Autoscaler | Mapping[str, Any] | None = None
    checkpoint_enabled: bool = False
    preemptible: bool = DEFAULT_WORKLOAD_PREEMPTIBLE
    terminal: Terminal | None = field(default=None, init=False, repr=False)
    _handler_reference_target: Callable[..., Any] = field(init=False, repr=False)

    @property
    def kind(self) -> DeploymentKind:
        return DeploymentKind.Web

    def __post_init__(self) -> None:
        self._handler_reference_target = self.app
        update_wrapper(self, self.app)
        WorkloadOptions.__post_init__(self)

    def local(self, *args: Any, **kwargs: Any) -> Any:
        if _is_asgi_call(args, kwargs):
            return _call_asgi_compatible(self.app, args[0], args[1], args[2])
        return self.app(*args, **kwargs)

    @property
    def resource_name(self) -> str:
        return self.name

    def workload_spec(self, *, source_sha256: str, image: ImageBuildResult) -> WorkloadSpec:
        return http_workload_spec(
            self,
            kind=self.http_kind,
            source_sha256=source_sha256,
            image=image,
            concurrency=self.concurrency,
            keep_warm=self.keep_warm,
            max_pending_tasks=self.max_pending_tasks,
        )

    def request(
        self,
        *,
        method: str = "POST",
        path: str = "",
        json: object | None = None,
        data: bytes | str | None = None,
        headers: Mapping[str, str] | None = None,
        params: Mapping[str, object] | Iterable[tuple[str, object]] | None = None,
        target: InvocationTargetName = "auto",
        deployment_name: str | None = None,
        deployment_version: int | None = None,
    ) -> EndpointResponse:
        """Send one request to a route of the running preview or the deployment."""
        url, token, timeout = resolve_url(
            self,
            kind=self.http_kind,
            options=InvocationOptions(
                target=target,
                deployment_name=deployment_name,
                deployment_version=deployment_version,
            ),
        )
        return send_request(
            url,
            method=method,
            path=path,
            json_body=json,
            data=data,
            headers=headers,
            params=params,
            token=token,
            timeout_seconds=timeout,
        )

    def handler_reference(self) -> str:
        return dotted_reference(self._handler_reference_target)

    def client_contract(self) -> None:
        """A web app reads its own requests, so calls to it have no declared arguments."""
        return None


@dataclass
class RealtimeASGI(ASGI):
    http_kind: ClassVar[str] = "realtime"

    def local(self, *args: Any, **kwargs: Any) -> Any:
        if _is_asgi_call(args, kwargs):
            return self._sockets(args[0], args[1], args[2])
        return self.app(*args, **kwargs)

    @cached_property
    def _sockets(self) -> RealtimeApp:
        from lazycloud.abstractions.realtime import RealtimeApp

        return RealtimeApp(self.app, self.concurrency or 1)


@dataclass(frozen=True, slots=True)
class RealtimeContext:
    scope: Mapping[str, Any]


def _call_asgi_compatible(
    app: Callable[..., Any],
    scope: ASGIMessage,
    receive: ASGIReceive,
    send: ASGISend,
) -> Any:
    if accepts_positional(app, 3):
        return app(scope, receive, send)
    candidate = _call_asgi_factory(app, scope)
    return candidate(scope, receive, send)


def _call_asgi_factory(app: Callable[..., Any], scope: ASGIMessage) -> Callable[..., Any]:
    candidate = app(RealtimeContext(scope=scope)) if accepts_positional(app, 1) else app()
    if not callable(candidate):
        msg = "ASGI handler must be an ASGI callable or return one"
        raise EndpointOperationError(msg)
    return candidate


def _is_asgi_call(args: tuple[Any, ...], kwargs: dict[str, Any]) -> bool:
    return len(args) == 3 and not kwargs and isinstance(args[0], Mapping)


def accepts_positional(value: Callable[..., Any], count: int) -> bool:
    try:
        signature = inspect.signature(value)
    except (TypeError, ValueError):
        return True
    positional = 0
    for parameter in signature.parameters.values():
        if parameter.kind is inspect.Parameter.VAR_POSITIONAL:
            return True
        if parameter.kind in POSITIONAL_KINDS:
            positional += 1
    return positional >= count


__all__ = [
    "ASGI",
    "Endpoint",
    "EndpointInvocation",
    "EndpointOperationError",
    "EndpointResponse",
    "RealtimeASGI",
]
