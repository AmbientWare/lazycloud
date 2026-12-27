from __future__ import annotations

import asyncio
import base64
from abc import ABC, abstractmethod
from collections.abc import Callable, Iterable, Iterator, Mapping, Sequence
from dataclasses import dataclass, field
from enum import StrEnum
from functools import partial
from typing import Annotated, Any, Generic, Literal, TypeVar, overload
from uuid import UUID

from pydantic import BaseModel, ConfigDict, JsonValue, PlainSerializer, TypeAdapter

from lazycloud._shared.arguments import read_result
from lazycloud.abstractions.http_calls import (
    EndpointResponse,
    call_body,
    deployed_address,
    request_method,
    request_timeout,
    send_request,
)
from lazycloud.aio import to_thread
from lazycloud.clients.api import ApiClient
from lazycloud.contracts.api import ClientContract
from lazycloud.control import api_client, require_workspace, resolve_control_client_config
from lazycloud.env import is_local, refuse_on_import
from lazycloud.session.calls import FunctionCaller, map_arguments
from lazycloud.session.task import FunctionCall
from lazycloud.terminal import Terminal

R = TypeVar("R")


def file_text(content: bytes | str) -> str:
    return base64.b64encode(content).decode("ascii") if isinstance(content, bytes) else content


FileContent = Annotated[bytes | str, PlainSerializer(file_text, when_used="json")]
"""A file a call takes, by its content or its URL. In a result it is the file's URL."""


def _file_argument(value: object) -> JsonValue:
    return file_text(value) if isinstance(value, bytes) else None


class ResourceKind(StrEnum):
    Function = "function"
    Endpoint = "endpoint"
    Web = "web"


class ResourceManifest(BaseModel):
    model_config = ConfigDict(extra="forbid", frozen=True)

    app: str
    name: str
    kind: ResourceKind
    deployment_id: UUID
    deployment_version: int
    release_id: UUID
    client_contract: ClientContract | None = None
    methods: tuple[str, ...] = ()
    timeout_seconds: int | None = None


class _FunctionCalls(ABC, Generic[R]):
    __slots__ = ()

    @abstractmethod
    def _connect(self) -> FunctionCaller[R]: ...

    def _caller(self) -> FunctionCaller[R]:
        refuse_on_import("remote function invocation")
        return self._connect()

    def remote(self, *args: Any, **kwargs: Any) -> R:
        caller = self._caller()
        return caller.run(caller.input(args, kwargs))

    async def async_remote(self, *args: Any, **kwargs: Any) -> R:
        return await to_thread(self.remote, *args, **kwargs)

    def spawn(self, *args: Any, **kwargs: Any) -> FunctionCall[R]:
        caller = self._caller()
        return caller.spawn([caller.input(args, kwargs)])[0]

    async def async_spawn(self, *args: Any, **kwargs: Any) -> FunctionCall[R]:
        return await to_thread(self.spawn, *args, **kwargs)

    def spawn_map(self, inputs: Sequence[Any]) -> list[FunctionCall[R]]:
        caller = self._caller()
        return caller.spawn([caller.input(map_arguments(value), {}) for value in inputs])

    @overload
    def map(
        self, inputs: Sequence[Any], *, return_exceptions: Literal[False] = False
    ) -> Iterator[R]: ...

    @overload
    def map(self, inputs: Sequence[Any], *, return_exceptions: bool) -> Iterator[R | Exception]: ...

    def map(self, inputs: Sequence[Any], *, return_exceptions: bool = False) -> Iterator[Any]:
        """Yield each input's value in input order; a failed call raises, or yields, its error."""
        caller = self._caller()
        yield from caller.map(
            [caller.input(map_arguments(value), {}) for value in inputs],
            return_exceptions=return_exceptions,
        )


@dataclass(slots=True)
class FunctionHandle(_FunctionCalls[R]):
    """A function of another project, called through its exported types."""

    manifest: ResourceManifest
    workspace: str
    read: Callable[[Any], R]
    _client: ApiClient | None = field(default=None, init=False, repr=False)

    @property
    def app(self) -> str:
        return self.manifest.app

    @property
    def name(self) -> str:
        return self.manifest.name

    def _connect(self) -> FunctionCaller[R]:
        if self._client is None:
            self._client = api_client(resolve_control_client_config(workspace=self.workspace))
        return FunctionCaller(
            self._client,
            self.workspace,
            self.app,
            self.name,
            read=self.read,
            replace=_file_argument,
        )


@dataclass(frozen=True, slots=True)
class DeployedFunction(_FunctionCalls[R]):
    """A function another program deployed, in any language. Calls run its active release."""

    app: str
    name: str
    returns: Any = Any
    workspace: str | None = None

    def _connect(self) -> FunctionCaller[R]:
        config = resolve_control_client_config(workspace=self.workspace)
        return FunctionCaller(
            api_client(config),
            require_workspace(config),
            self.app,
            self.name,
            read=partial(read_result, TypeAdapter(self.returns)),
            terminal=Terminal(default_enabled=is_local()),
        )


@overload
def lookup(app: str, name: str, *, workspace: str | None = None) -> DeployedFunction[Any]: ...


@overload
def lookup(
    app: str, name: str, *, returns: type[R], workspace: str | None = None
) -> DeployedFunction[R]: ...


def lookup(
    app: str, name: str, *, returns: Any = Any, workspace: str | None = None
) -> DeployedFunction[Any]:
    """The deployed function `name` of `app`, in any language.

    Its results are read as `returns`, or as plain JSON values without it.
    """
    return DeployedFunction(app, name, returns, workspace)


@dataclass(slots=True)
class _HttpHandle:
    manifest: ResourceManifest
    workspace: str

    @property
    def app(self) -> str:
        return self.manifest.app

    @property
    def name(self) -> str:
        return self.manifest.name

    def _send(
        self,
        *,
        method: str,
        path: str = "",
        json_body: object | None = None,
        data: bytes | str | None = None,
        headers: Mapping[str, object] | None = None,
        params: Mapping[str, object] | Iterable[tuple[str, object]] | None = None,
    ) -> EndpointResponse:
        config = resolve_control_client_config(workspace=self.workspace)
        with api_client(config) as client:
            url, authorized = deployed_address(
                client, self.workspace, self.app, self.manifest.kind.value, self.name
            )
        return send_request(
            url,
            method=method,
            path=path,
            json_body=json_body,
            data=data,
            headers=headers,
            params=params,
            token=config.token if authorized else None,
            timeout_seconds=request_timeout(self.manifest.timeout_seconds),
        )


class EndpointHandle(_HttpHandle):
    def request(self, *args: Any, **kwargs: Any) -> EndpointResponse:
        return self._send(
            method=request_method(self.manifest.methods),
            json_body=call_body(args, kwargs, reference=_file_argument),
        )

    async def async_request(self, *args: Any, **kwargs: Any) -> EndpointResponse:
        return await asyncio.to_thread(self.request, *args, **kwargs)


class WebHandle(_HttpHandle):
    def request(
        self,
        *,
        method: str = "POST",
        path: str = "",
        json: object | None = None,
        data: bytes | str | None = None,
        headers: Mapping[str, object] | None = None,
        params: Mapping[str, object] | Iterable[tuple[str, object]] | None = None,
    ) -> EndpointResponse:
        return self._send(
            method=method, path=path, json_body=json, data=data, headers=headers, params=params
        )

    async def async_request(
        self,
        *,
        method: str = "POST",
        path: str = "",
        json: object | None = None,
        data: bytes | str | None = None,
        headers: Mapping[str, object] | None = None,
        params: Mapping[str, object] | Iterable[tuple[str, object]] | None = None,
    ) -> EndpointResponse:
        return await asyncio.to_thread(
            self.request,
            method=method,
            path=path,
            json=json,
            data=data,
            headers=headers,
            params=params,
        )


__all__ = [
    "DeployedFunction",
    "EndpointHandle",
    "FunctionHandle",
    "ResourceKind",
    "ResourceManifest",
    "WebHandle",
    "lookup",
]
