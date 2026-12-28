from __future__ import annotations

from collections.abc import Callable, Iterable
from dataclasses import dataclass, field
from functools import update_wrapper
from typing import TYPE_CHECKING, Any, Generic, ParamSpec, TypeVar

from lazycloud._invocation import encode_arguments, refuse_file_outputs
from lazycloud._shared.deployment_records import DEFAULT_ENDPOINT_RETRIES
from lazycloud._shared.deployments import DeploymentKind
from lazycloud._shared.requests import Request, answered_request
from lazycloud.abstractions.function import TypedHandler
from lazycloud.abstractions.http_calls import (
    RequestTarget,
    Response,
    Via,
    call_body,
    past_platform_timeout,
    request_method,
    send_to_workload,
)
from lazycloud.abstractions.http_workload import HttpDefinition, HttpOptions
from lazycloud.abstractions.metadata import SchemaInput, retry_policy_config, retry_policy_spec
from lazycloud.abstractions.options import RetryPolicy
from lazycloud.env import is_local
from lazycloud.exceptions import FunctionOperationError

if TYPE_CHECKING:
    from lazycloud.abstractions.image import BuiltImage
    from lazycloud.contracts.api import ClientContract, WorkloadSpec

P = ParamSpec("P")
R = TypeVar("R")


_METHODS = ("DELETE", "GET", "HEAD", "OPTIONS", "PATCH", "POST", "PUT", "TRACE")


def _method(value: str) -> str:
    name = value.strip().upper()
    if name not in _METHODS:
        raise ValueError(f"methods: {value!r} is not one of {', '.join(_METHODS)}")
    return name


@dataclass(kw_only=True, eq=False)
class Endpoint(TypedHandler[P, R], HttpOptions):
    """A Python function that answers HTTP requests, as `App.endpoint` registers it."""

    _func: Callable[P, R]
    route: str | None = None
    methods: Iterable[str] = ()
    retries: int | None = None
    retry_policy: RetryPolicy | None = None
    retry_delay: float | None = None
    inputs: SchemaInput = None
    outputs: SchemaInput = None

    def __post_init__(self) -> None:
        super().__post_init__()
        update_wrapper(self, self._func)
        self.methods = [_method(method) for method in self.methods]
        self._retry_policy = retry_policy_config(
            self.retry_policy,
            retries=self.retries,
            retry_delay=self.retry_delay,
            default_retries=DEFAULT_ENDPOINT_RETRIES,
        )
        refuse_file_outputs(self.outputs)
        self._definition = EndpointDefinition(self, self._func)

    def __call__(self, /, *args: P.args, **kwargs: P.kwargs) -> R:
        if is_local():
            raise FunctionOperationError(
                f"{self.name} is an endpoint: call it with .request(...), "
                "or with .local(...) in this process"
            )
        return self.local(*args, **kwargs)

    def request(self, /, *args: P.args, **kwargs: P.kwargs) -> Response:
        """Call the running preview, or else the deployment, with these arguments as JSON."""
        return self.target().request(*args, **kwargs)

    def target(
        self, via: Via = "any", *, name: str | None = None, version: int | None = None
    ) -> TargetedEndpoint[P, R]:
        """Choose what answers `request`.

        `via` is "preview", "deployed", or "any": a preview that runs on this machine
        and else the deployment. `name` is the deployed workload's name when it is
        another one, and `version` a deployed version other than the active one.
        """
        return TargetedEndpoint(self, RequestTarget(via, name, version))


@dataclass(frozen=True)
class TargetedEndpoint(Generic[P, R]):
    """An endpoint and what answers its requests, as `Endpoint.target` chose it."""

    _endpoint: Endpoint[P, R] = field(repr=False)
    _target: RequestTarget

    def request(self, /, *args: P.args, **kwargs: P.kwargs) -> Response:
        """Call the endpoint with these arguments as JSON."""
        endpoint = self._endpoint
        encoded_args, encoded_kwargs = encode_arguments(
            endpoint._func, args, kwargs, endpoint.inputs
        )
        return send_to_workload(
            endpoint._connection,
            "endpoint",
            endpoint._app,
            endpoint.name,
            workspace=endpoint._workspace,
            timeout=past_platform_timeout(endpoint.timeout),
            target=self._target,
            authorized=endpoint.authorized,
            method=request_method(endpoint.methods),
            json=call_body(encoded_args, encoded_kwargs),
        )


def current_request() -> Request:
    """The HTTP request the running endpoint answers.

    Raises `FunctionOperationError` anywhere else, and in a thread the handler started.
    """
    request = answered_request()
    if request is None:
        raise FunctionOperationError(
            "current_request() has no request here; call it while an endpoint answers one"
        )
    return request


class EndpointDefinition(HttpDefinition[Endpoint[..., Any]]):
    kind = DeploymentKind.endpoint
    http_kind = "endpoint"

    def client_contract(self) -> ClientContract:
        return self.options._contract(self.kind)

    def workload_spec(self, *, source_sha256: str, image: BuiltImage) -> WorkloadSpec:
        options = self.options
        route = options.route
        return self._http_spec(
            source_sha256=source_sha256,
            image=image,
            http={
                "route": "/" + route.lstrip("/") if route is not None else None,
                "methods": options.methods or None,
            },
            retry_policy=retry_policy_spec(options._retry_policy),
        )


__all__ = ["Endpoint", "TargetedEndpoint", "current_request"]
