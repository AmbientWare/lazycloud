from __future__ import annotations

import inspect
from collections.abc import Awaitable, Callable, Mapping
from dataclasses import dataclass, field
from functools import cached_property, update_wrapper
from typing import TYPE_CHECKING, Any, TypeAlias

from lazycloud._shared.callables import DecoratedApplication
from lazycloud._shared.deployments import DeploymentKind
from lazycloud.abstractions.http_calls import (
    QueryParameters,
    RequestTarget,
    Response,
    Via,
    past_platform_timeout,
    send_to_workload,
)
from lazycloud.abstractions.http_workload import HttpDefinition, HttpOptions
from lazycloud.env import is_local
from lazycloud.exceptions import FunctionOperationError

if TYPE_CHECKING:
    from lazycloud.abstractions.realtime import RealtimeApp

AsgiMessage: TypeAlias = dict[str, Any]
AsgiReceive: TypeAlias = Callable[[], Awaitable[AsgiMessage]]
AsgiSend: TypeAlias = Callable[[AsgiMessage], Awaitable[None]]

POSITIONAL_KINDS = {
    inspect.Parameter.POSITIONAL_ONLY,
    inspect.Parameter.POSITIONAL_OR_KEYWORD,
}


@dataclass(frozen=True, slots=True)
class RealtimeContext:
    """The connection a realtime handler answers, as its ASGI scope."""

    scope: Mapping[str, Any]


@dataclass(kw_only=True, eq=False)
class _Application(DecoratedApplication, HttpOptions):
    _func: Callable[..., Any]

    def __post_init__(self) -> None:
        super().__post_init__()
        update_wrapper(self, self._func)

    def __call__(self, /, *args: Any, **kwargs: Any) -> Any:
        if is_local():
            raise FunctionOperationError(
                f"{self.name} answers over HTTP; call .local(...) to run it in this process"
            )
        return self.local(*args, **kwargs)

    def local(self, /, *args: Any, **kwargs: Any) -> Any:
        """Call what the decorator wraps, in this process."""
        if len(args) == 3 and not kwargs and isinstance(args[0], Mapping):
            return self._serve(args[0], args[1], args[2])
        return self._func(*args, **kwargs)


@dataclass(kw_only=True, eq=False)
class Web(_Application):
    """A web app, as `App.web` registers it."""

    def __post_init__(self) -> None:
        super().__post_init__()
        self._definition = WebDefinition(self, self._func)

    def request(
        self,
        *,
        method: str = "POST",
        path: str = "",
        query: QueryParameters | None = None,
        headers: Mapping[str, str] | None = None,
        body: bytes | str | None = None,
        json: object | None = None,
    ) -> Response:
        """Send one request to the running preview, or else to the deployment."""
        return self.target().request(
            method=method, path=path, query=query, headers=headers, body=body, json=json
        )

    def target(
        self, via: Via = "any", *, name: str | None = None, version: int | None = None
    ) -> TargetedWeb:
        """Choose what answers `request`.

        `via` is "preview", "deployed", or "any": a preview that runs on this machine
        and else the deployment. `name` is the deployed workload's name when it is
        another one, and `version` a deployed version other than the active one.
        """
        return TargetedWeb(self, RequestTarget(via, name, version))

    def _serve(self, scope: AsgiMessage, receive: AsgiReceive, send: AsgiSend) -> Any:
        if accepts_positional(self._func, 3):
            return self._func(scope, receive, send)
        return _made_application(self._func, scope)(scope, receive, send)


@dataclass(frozen=True)
class TargetedWeb:
    """A web app and what answers its requests, as `Web.target` chose it."""

    _web: Web = field(repr=False)
    _target: RequestTarget

    def request(
        self,
        *,
        method: str = "POST",
        path: str = "",
        query: QueryParameters | None = None,
        headers: Mapping[str, str] | None = None,
        body: bytes | str | None = None,
        json: object | None = None,
    ) -> Response:
        """Send one request to the web app."""
        web = self._web
        return send_to_workload(
            web._connection,
            "web",
            web._app,
            web.name,
            workspace=web._workspace,
            timeout=past_platform_timeout(web.timeout),
            target=self._target,
            authorized=web.authorized,
            method=method,
            path=path,
            query=query,
            headers=headers,
            body=body,
            json=json,
        )


@dataclass(kw_only=True, eq=False)
class Realtime(_Application):
    """A WebSocket handler, as `App.realtime` registers it."""

    def __post_init__(self) -> None:
        super().__post_init__()
        self._definition = RealtimeDefinition(self, self._func)

    def _serve(self, scope: AsgiMessage, receive: AsgiReceive, send: AsgiSend) -> Any:
        return self._sockets(scope, receive, send)

    @cached_property
    def _sockets(self) -> RealtimeApp:
        from lazycloud.abstractions.realtime import RealtimeApp

        return RealtimeApp(self._func, self.concurrency or 1)


class WebDefinition(HttpDefinition[Web]):
    kind = DeploymentKind.web
    http_kind = "web"


class RealtimeDefinition(HttpDefinition[Realtime]):
    kind = DeploymentKind.web
    http_kind = "realtime"


def _made_application(make: Callable[..., Any], scope: AsgiMessage) -> Callable[..., Any]:
    made = make(RealtimeContext(scope=scope)) if accepts_positional(make, 1) else make()
    if not callable(made):
        raise FunctionOperationError("a web app is an ASGI application or a function returning one")
    return made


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


__all__ = ["Realtime", "RealtimeContext", "TargetedWeb", "Web"]
