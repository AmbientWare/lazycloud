"""Workloads that another program deployed, in any language.

The packages `lazycloud app export` writes call an app through the classes here.
"""

from __future__ import annotations

import base64
from collections.abc import Iterable, Iterator, Mapping, Sequence
from dataclasses import dataclass, field
from functools import partial
from typing import Annotated, Any, Generic, Literal, TypeVar, overload

from pydantic import JsonValue, PlainSerializer, TypeAdapter

from lazycloud._shared.arguments import read_result
from lazycloud._shared.serialization import no_reference
from lazycloud.abstractions.http_calls import (
    QueryParameters,
    Response,
    call_body,
    lookup_connection,
    read_answer,
    request_method,
    send_within,
)
from lazycloud.aio import to_thread
from lazycloud.control import ApiConnection
from lazycloud.env import refuse_on_import
from lazycloud.schema import File, FileValue
from lazycloud.session.calls import FunctionCaller, map_arguments
from lazycloud.session.task import Call
from lazycloud.terminal import sdk_terminal

R = TypeVar("R")


def file_text(content: bytes | str) -> str:
    return base64.b64encode(content).decode("ascii") if isinstance(content, bytes) else content


FileContent = Annotated[bytes | str, PlainSerializer(file_text, when_used="json")]
"""A file a call takes, by its content or its URL. In a result it is the file's URL."""


def _file_argument(value: object) -> JsonValue:
    if value is None or isinstance(value, str | int | float | list | dict):
        return None
    if isinstance(value, FileValue):
        return File().encode_input(value)
    return None


@dataclass(frozen=True, slots=True)
class DeployedFunction(Generic[R]):
    """A function another program deployed. Calls run its active release."""

    app: str
    name: str
    workspace: str | None = field(default=None, kw_only=True)
    returns: Any = field(default=Any, kw_only=True)
    """What its results are read as, by default plain JSON values."""
    _takes_files: bool = field(default=True, kw_only=True, repr=False)
    _connection: ApiConnection = field(
        default_factory=ApiConnection, init=False, repr=False, compare=False
    )

    def remote(self, /, *args: Any, **kwargs: Any) -> R:
        """Run one task, print its output as it arrives and return its value."""
        caller = self._caller()
        return caller.run(caller.input(args, kwargs))

    async def async_remote(self, /, *args: Any, **kwargs: Any) -> R:
        """`remote` for asyncio code. Cancelling it cancels the task."""
        return await to_thread(self.remote, *args, **kwargs)

    def spawn(self, /, *args: Any, **kwargs: Any) -> Call[R]:
        """Submit one task and return its call without waiting for it."""
        caller = self._caller()
        return caller.spawn([caller.input(args, kwargs)])[0]

    async def async_spawn(self, /, *args: Any, **kwargs: Any) -> Call[R]:
        """`spawn` for asyncio code."""
        return await to_thread(self.spawn, *args, **kwargs)

    def spawn_map(self, inputs: Sequence[Any]) -> list[Call[R]]:
        """Submit one task per input, in batches, and return the calls in input order."""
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

    def _caller(self) -> FunctionCaller[R]:
        refuse_on_import("a remote call")
        client, workspace = self._connection.session(self.workspace)
        return FunctionCaller(
            client,
            workspace,
            self.app,
            self.name,
            read=partial(read_result, TypeAdapter(self.returns)),
            terminal=sdk_terminal(),
            replace=_file_argument if self._takes_files else no_reference,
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
    return DeployedFunction(app, name, returns=returns, workspace=workspace)


@dataclass(frozen=True, slots=True)
class DeployedEndpoint(Generic[R]):
    """An endpoint another program deployed."""

    app: str
    name: str
    methods: Iterable[str] = ()
    """The methods it answers; POST among them when left out."""
    timeout: int | None = None
    """The seconds after which a call gives up on an answer; 120 when left out."""
    workspace: str | None = field(default=None, kw_only=True)
    returns: Any = field(default=Any, kw_only=True)
    """What `call` reads an answer as, by default plain JSON values."""
    _takes_files: bool = field(default=True, kw_only=True, repr=False)
    _connection: ApiConnection = field(
        default_factory=lookup_connection, init=False, repr=False, compare=False
    )

    def call(self, /, *args: Any, **kwargs: Any) -> R:
        """Call the endpoint with these arguments and return its answer.

        One that is not a success raises `ApiError`.
        """
        return read_answer(self.request(*args, **kwargs), self.returns)

    async def async_call(self, /, *args: Any, **kwargs: Any) -> R:
        """`call` for asyncio code."""
        return await to_thread(self.call, *args, **kwargs)

    def request(self, /, *args: Any, **kwargs: Any) -> Response:
        """Send these arguments as JSON and return the response, whatever its status."""
        return send_within(
            self.timeout,
            self._connection,
            "endpoint",
            self.app,
            self.name,
            workspace=self.workspace,
            method=request_method(self.methods),
            json=call_body(
                args, kwargs, reference=_file_argument if self._takes_files else no_reference
            ),
        )

    async def async_request(self, /, *args: Any, **kwargs: Any) -> Response:
        """`request` for asyncio code."""
        return await to_thread(self.request, *args, **kwargs)


@dataclass(frozen=True, slots=True)
class DeployedWeb:
    """A web app another program deployed."""

    app: str
    name: str
    timeout: int | None = None
    """The seconds after which a call gives up on an answer; 120 when left out."""
    workspace: str | None = field(default=None, kw_only=True)
    _connection: ApiConnection = field(
        default_factory=lookup_connection, init=False, repr=False, compare=False
    )

    def request(
        self,
        *,
        method: str = "POST",
        path: str = "",
        query: QueryParameters | None = None,
        headers: Mapping[str, object] | None = None,
        body: bytes | str | None = None,
        json: object | None = None,
    ) -> Response:
        """Send one request to the web app."""
        return send_within(
            self.timeout,
            self._connection,
            "web",
            self.app,
            self.name,
            workspace=self.workspace,
            method=method,
            path=path,
            query=query,
            headers=headers,
            body=body,
            json=json,
        )

    async def async_request(
        self,
        *,
        method: str = "POST",
        path: str = "",
        query: QueryParameters | None = None,
        headers: Mapping[str, object] | None = None,
        body: bytes | str | None = None,
        json: object | None = None,
    ) -> Response:
        """`request` for asyncio code."""
        return await to_thread(
            self.request,
            method=method,
            path=path,
            query=query,
            headers=headers,
            body=body,
            json=json,
        )


__all__ = ["DeployedEndpoint", "DeployedFunction", "DeployedWeb", "FileContent", "lookup"]
