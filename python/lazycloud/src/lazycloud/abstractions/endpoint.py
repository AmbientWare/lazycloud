from __future__ import annotations

import inspect
import json
import types
from collections.abc import AsyncIterator, Awaitable, Callable, Iterable, Iterator, Mapping
from dataclasses import dataclass, field
from functools import update_wrapper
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
    runtime_checkable,
)

from pydantic import JsonValue

from lazycloud._invocation import encode_arguments
from lazycloud._shared.autoscaling import Autoscaler
from lazycloud._shared.deployment_records import (
    DEFAULT_CPU,
    DEFAULT_HTTP_MEMORY,
    DEFAULT_WORKLOAD_PREEMPTIBLE,
    CpuRequest,
    MemoryRequest,
)
from lazycloud._shared.deployments import DEFAULT_ENDPOINT_METHODS, DeploymentKind
from lazycloud._shared.serialization import to_json_value
from lazycloud._shared.tasks import RetryPolicy, TaskPolicy
from lazycloud.abstractions.function import HandlerCallable
from lazycloud.abstractions.http_calls import (
    EndpointResponse,
    InvocationOptions,
    InvocationTargetName,
    http_workload_spec,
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
    from lazycloud.abstractions.shell import ShellSession
    from lazycloud.contracts.api import ClientContract, Deployment, Preview, WorkloadSpec
    from lazycloud.terminal import Terminal

P = ParamSpec("P")
R = TypeVar("R")

ASGIMessage: TypeAlias = dict[str, Any]
ASGIReceive: TypeAlias = Callable[[], Awaitable[ASGIMessage]]
ASGISend: TypeAlias = Callable[[ASGIMessage], Awaitable[None]]


@runtime_checkable
class RealtimeAsyncIterable(Protocol):
    def __aiter__(self) -> AsyncIterator[Any]: ...


@runtime_checkable
class RealtimeIterable(Protocol):
    def __iter__(self) -> Iterator[Any]: ...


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
    task_policy: TaskPolicy | Mapping[str, Any] | None
    authorized: bool | None
    terminal: Terminal | None
    _handler_reference_override: str | None

    def local(self, *args: Any, **kwargs: Any) -> Any:
        raise NotImplementedError

    def handler_reference(self) -> str:
        raise NotImplementedError

    def __call__(self, *args: Any, **kwargs: Any) -> Any:
        if not is_local():
            return self.local(*args, **kwargs)
        raise EndpointOperationError(ENDPOINT_DIRECT_CALL_ERROR)

    def effective_timeout_seconds(self) -> int | None:
        return _effective_timeout_seconds(self.task_policy, self.timeout_seconds)

    def source(self, root: Path) -> WorkloadSource:
        return module_source(self.handler_reference(), root)

    def set_handler(self, handler: str) -> None:
        self._handler_reference_override = handler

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
    route: str = "/"
    domain: str | None = None
    methods: list[str] = field(default_factory=lambda: list(DEFAULT_ENDPOINT_METHODS))
    cpu: CpuRequest | None = DEFAULT_CPU
    memory: MemoryRequest | None = DEFAULT_HTTP_MEMORY
    timeout_seconds: int | None = 180
    retries: int | None = None
    retry_policy: RetryPolicyInput = None
    retry_delay_seconds: float | None = None
    workers: int = 1
    concurrency: int = 1
    keep_warm: int | None = 180
    max_pending_tasks: int | None = 100
    callback_url: str | None = None
    authorized: bool | None = True
    on_start: LifecycleHookInput = None
    autoscaler: Autoscaler | Mapping[str, Any] | None = None
    task_policy: TaskPolicy | Mapping[str, Any] | None = None
    checkpoint_enabled: bool = False
    inputs: SchemaInput = None
    outputs: SchemaInput = None
    preemptible: bool = DEFAULT_WORKLOAD_PREEMPTIBLE
    terminal: Terminal | None = field(default=None, init=False, repr=False)
    _handler_reference_override: str | None = field(default=None, init=False, repr=False)

    @property
    def kind(self) -> DeploymentKind:
        return DeploymentKind.Endpoint

    def __post_init__(self) -> None:
        update_wrapper(self, self.func)
        self.methods = list(self.methods or DEFAULT_ENDPOINT_METHODS)
        WorkloadOptions.__post_init__(self)

    def workload_spec(self, *, source_sha256: str, image: ImageBuildResult) -> WorkloadSpec:
        policy = retry_policy_config(
            self.retry_policy, retries=self.retries, retry_delay_seconds=self.retry_delay_seconds
        )
        return http_workload_spec(
            self,
            kind=self.http_kind,
            source_sha256=source_sha256,
            image=image,
            concurrency=self.concurrency,
            keep_warm=self.keep_warm,
            max_pending_tasks=self.max_pending_tasks,
            retry_policy=policy or RetryPolicy(max_attempts=1),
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
        return self._handler_reference_override or dotted_reference(self.func)

    def client_contract(self) -> ClientContract | None:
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
        payload: dict[str, JsonValue] = {
            "args": [to_json_value(arg) for arg in encoded_args],
            "kwargs": {key: to_json_value(value) for key, value in encoded_kwargs.items()},
        }
        return send_request(
            url,
            method=request_method(owner.methods),
            json_body=payload,
            token=token,
            timeout_seconds=timeout,
        )


def request_method(methods: list[str]) -> str:
    selected = [method.strip().upper() for method in methods if method.strip()]
    if "POST" in selected:
        return "POST"
    return selected[0] if selected else "POST"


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
    route: str = "/"
    domain: str | None = None
    cpu: CpuRequest | None = DEFAULT_CPU
    memory: MemoryRequest | None = DEFAULT_HTTP_MEMORY
    timeout_seconds: int | None = 180
    workers: int = 1
    concurrent_requests: int = 1
    keep_warm_seconds: int = 180
    max_pending_tasks: int = 100
    authorized: bool | None = True
    callback_url: str | None = None
    on_start: LifecycleHookInput = None
    autoscaler: Autoscaler | Mapping[str, Any] | None = None
    task_policy: TaskPolicy | Mapping[str, Any] | None = None
    checkpoint_enabled: bool = False
    preemptible: bool = DEFAULT_WORKLOAD_PREEMPTIBLE
    terminal: Terminal | None = field(default=None, init=False, repr=False)
    _handler_reference_target: Callable[..., Any] = field(init=False, repr=False)
    _handler_reference_override: str | None = field(default=None, init=False, repr=False)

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
            concurrency=self.concurrent_requests,
            keep_warm=self.keep_warm_seconds,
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
        return self._handler_reference_override or dotted_reference(self._handler_reference_target)

    def client_contract(self) -> None:
        """A web app reads its own requests, so calls to it have no declared arguments."""
        return None


@dataclass
class RealtimeASGI(ASGI):
    def __post_init__(self) -> None:
        super().__post_init__()
        self.app = _RealtimeWebSocketApp(self.app)

    http_kind: ClassVar[str] = "realtime"


class _RealtimeWebSocketApp:
    def __init__(self, handler: Callable[..., Any]) -> None:
        self.handler = handler

    async def __call__(self, scope: ASGIMessage, receive: ASGIReceive, send: ASGISend) -> None:
        if scope.get("type") != "websocket":
            await _send_asgi_response(send, 404, b"not found")
            return
        context = _RealtimeContext(scope=scope)
        await send({"type": "websocket.accept"})
        while True:
            message = await receive()
            message_type = str(message.get("type", ""))
            if message_type == "websocket.disconnect":
                return
            if message_type == "websocket.connect":
                continue
            if message_type != "websocket.receive":
                continue
            output = _invoke_realtime_handler(self.handler, context, _websocket_payload(message))
            await _send_realtime_output(send, output)


@dataclass(frozen=True, slots=True)
class _RealtimeContext:
    scope: Mapping[str, Any]


async def _send_asgi_response(send: ASGISend, status_code: int, body: bytes) -> None:
    await send(
        {
            "type": "http.response.start",
            "status": status_code,
            "headers": [(b"content-type", b"text/plain; charset=utf-8")],
        }
    )
    await send({"type": "http.response.body", "body": body})


def _websocket_payload(message: ASGIMessage) -> str | bytes | Any:
    if "text" in message:
        return message["text"]
    if "bytes" in message:
        return message["bytes"]
    if "json" in message:
        return message["json"]
    return None


def _invoke_realtime_handler(
    handler: Callable[..., Any],
    context: _RealtimeContext,
    payload: Any,
) -> Any:
    if _callable_accepts_args(handler, 2):
        return handler(context, payload)
    if _callable_accepts_args(handler, 1):
        return handler(payload)
    return handler()


async def _send_realtime_output(send: ASGISend, output: Any) -> None:
    output = await _resolve_awaitable(output)
    if isinstance(output, RealtimeAsyncIterable):
        async for item in output:
            await _send_single_realtime_output(send, item)
        return
    if isinstance(output, RealtimeIterable) and _is_generator(output):
        for item in output:
            await _send_single_realtime_output(send, item)
        return
    await _send_single_realtime_output(send, output)


def _is_generator(value: RealtimeIterable) -> bool:
    return isinstance(value, types.GeneratorType)


async def _send_single_realtime_output(send: ASGISend, output: Any) -> None:
    output = await _resolve_awaitable(output)
    if output is None:
        return
    if isinstance(output, memoryview):
        await send({"type": "websocket.send", "bytes": output.tobytes()})
        return
    if isinstance(output, bytes | bytearray):
        await send({"type": "websocket.send", "bytes": bytes(output)})
        return
    if isinstance(output, str):
        await send({"type": "websocket.send", "text": output})
        return
    await send({"type": "websocket.send", "text": json.dumps(output)})


async def _resolve_awaitable(value: Any) -> Any:
    if inspect.isawaitable(value):
        return await value
    return value


def _call_asgi_compatible(
    app: Callable[..., Any],
    scope: ASGIMessage,
    receive: ASGIReceive,
    send: ASGISend,
) -> Any:
    if _callable_accepts_args(app, 3):
        return app(scope, receive, send)
    candidate = _call_asgi_factory(app, scope)
    return candidate(scope, receive, send)


def _call_asgi_factory(app: Callable[..., Any], scope: ASGIMessage) -> Callable[..., Any]:
    candidate = app(_RealtimeContext(scope=scope)) if _callable_accepts_args(app, 1) else app()
    if not callable(candidate):
        msg = "ASGI handler must be an ASGI callable or return one"
        raise EndpointOperationError(msg)
    return candidate


def _is_asgi_call(args: tuple[Any, ...], kwargs: dict[str, Any]) -> bool:
    return len(args) == 3 and not kwargs and isinstance(args[0], Mapping)


def _callable_accepts_args(value: Callable[..., Any], count: int) -> bool:
    try:
        signature = inspect.signature(value)
    except (TypeError, ValueError):
        return True
    positional = 0
    for parameter in signature.parameters.values():
        if parameter.kind is inspect.Parameter.VAR_POSITIONAL:
            return True
        if parameter.kind in {
            inspect.Parameter.POSITIONAL_ONLY,
            inspect.Parameter.POSITIONAL_OR_KEYWORD,
        }:
            positional += 1
    return positional >= count


def _effective_timeout_seconds(
    task_policy: TaskPolicy | Mapping[str, Any] | None,
    timeout_seconds: int | None,
) -> int | None:
    if isinstance(task_policy, TaskPolicy) and task_policy.timeout_seconds is not None:
        return task_policy.timeout_seconds
    if isinstance(task_policy, Mapping):
        value = task_policy.get("timeout_seconds")
        if isinstance(value, int):
            return value
    return timeout_seconds


__all__ = [
    "ASGI",
    "Endpoint",
    "EndpointInvocation",
    "EndpointOperationError",
    "EndpointResponse",
    "RealtimeASGI",
]
