from __future__ import annotations

import asyncio
from collections.abc import Callable, Iterable, Iterator, Mapping, Sequence
from dataclasses import dataclass, field
from enum import StrEnum
from typing import Any, Generic, TypeVar
from uuid import UUID

from pydantic import BaseModel, ConfigDict

from lazycloud._shared.serialization import to_json_value
from lazycloud.abstractions.http_calls import EndpointResponse, request_timeout, send_request
from lazycloud.aio import to_thread
from lazycloud.clients.api import ApiClient
from lazycloud.contracts.api import ClientContract
from lazycloud.control import api_client, resolve_control_client_config
from lazycloud.exceptions import SdkError
from lazycloud.session.calls import FunctionCaller, map_arguments
from lazycloud.session.task import FunctionCall

R = TypeVar("R")


class ClientHandleError(SdkError):
    pass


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
    # None for a web app, which describes its routes itself.
    client_contract: ClientContract | None = None
    url: str | None = None
    methods: tuple[str, ...] = ()
    authorized: bool = True
    timeout_seconds: int | None = None


@dataclass(slots=True)
class FunctionHandle(Generic[R]):
    """A function of another project, called through its exported types."""

    manifest: ResourceManifest
    endpoint: str
    workspace: str
    read: Callable[[Any], R]
    _client: ApiClient | None = field(default=None, init=False, repr=False)

    @property
    def app(self) -> str:
        return self.manifest.app

    @property
    def name(self) -> str:
        return self.manifest.name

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

    def map(self, inputs: Sequence[Any]) -> Iterator[R | None]:
        caller = self._caller()
        yield from caller.map([caller.input(map_arguments(value), {}) for value in inputs])

    def _caller(self) -> FunctionCaller[R]:
        if self._client is None:
            config = resolve_control_client_config(endpoint=self.endpoint, workspace=self.workspace)
            self._client = api_client(config)
        return FunctionCaller(
            self._client,
            self.workspace,
            self.app,
            self.name,
            read=self.read,
        )


@dataclass(slots=True)
class _HttpHandle:
    manifest: ResourceManifest
    endpoint: str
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
        headers: Mapping[str, str] | None = None,
        params: Mapping[str, object] | Iterable[tuple[str, object]] | None = None,
    ) -> EndpointResponse:
        url = self.manifest.url
        if url is None:
            msg = f"{self.manifest.kind.value} {self.name} was exported without a URL"
            raise ClientHandleError(msg)
        token = (
            resolve_control_client_config(endpoint=self.endpoint, workspace=self.workspace).token
            if self.manifest.authorized
            else None
        )
        return send_request(
            url,
            method=method,
            path=path,
            json_body=json_body,
            data=data,
            headers=headers,
            params=params,
            token=token,
            timeout_seconds=request_timeout(self.manifest.timeout_seconds),
        )


class EndpointHandle(_HttpHandle):
    def request(self, *args: Any, **kwargs: Any) -> EndpointResponse:
        allowed = [method.upper() for method in self.manifest.methods]
        method = "POST" if "POST" in allowed or not allowed else allowed[0]
        return self._send(
            method=method,
            json_body={
                "args": to_json_value(args),
                "kwargs": to_json_value(kwargs),
            },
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
        headers: Mapping[str, str] | None = None,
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
        headers: Mapping[str, str] | None = None,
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
    "ClientHandleError",
    "EndpointHandle",
    "FunctionHandle",
    "ResourceKind",
    "ResourceManifest",
    "WebHandle",
]
