from __future__ import annotations

from collections.abc import Callable, Iterator, Mapping, Sequence
from dataclasses import dataclass, field
from functools import cached_property, update_wrapper
from typing import TYPE_CHECKING, Any, Generic, Literal, ParamSpec, TypeVar, overload

from lazycloud._invocation import encode_arguments, prepare_arguments, serialize_result
from lazycloud._shared.callables import DecoratedHandler, result_reader
from lazycloud._shared.deployment_records import DEFAULT_FUNCTION_RETRIES
from lazycloud._shared.deployments import DeploymentKind
from lazycloud._shared.tasks import RetryPolicy
from lazycloud.abstractions.deployable import Previewable
from lazycloud.abstractions.metadata import (
    HandlerDefinition,
    HandlerOptions,
    HookInput,
    SchemaInput,
    retry_policy_config,
    retry_policy_spec,
)
from lazycloud.aio import to_thread
from lazycloud.control import api_session
from lazycloud.env import refuse_on_import

if TYPE_CHECKING:
    from uuid import UUID

    from lazycloud.abstractions.image import BuiltImage
    from lazycloud.clients.api import ApiClient
    from lazycloud.contracts.api import ClientContract, TaskInput, WorkloadSpec
    from lazycloud.session.calls import FunctionCaller
    from lazycloud.session.task import Call

P = ParamSpec("P")
R = TypeVar("R")


class TypedHandler(DecoratedHandler, Generic[P, R]):
    """A Python function whose arguments and result cross the platform as JSON."""

    _func: Callable[P, R]
    inputs: SchemaInput
    outputs: SchemaInput

    def local(self, *args: P.args, **kwargs: P.kwargs) -> R:
        """Run the function in this process."""
        if self.inputs is None:
            return serialize_result(self._func, self._func(*args, **kwargs), self.outputs)
        return self._invoke(args, kwargs)

    def _invoke(self, args: tuple[Any, ...], kwargs: dict[str, Any]) -> R:
        prepared_args, prepared_kwargs = prepare_arguments(self._func, args, kwargs, self.inputs)
        result = self._func(*prepared_args, **prepared_kwargs)
        return serialize_result(self._func, result, self.outputs)

    def _contract(self, kind: DeploymentKind) -> ClientContract:
        from lazycloud.client_contracts import build_client_contract

        return build_client_contract(
            self._func, kind=kind, inputs=self.inputs, outputs=self.outputs
        )


@dataclass(kw_only=True, eq=False)
class Function(Previewable, TypedHandler[P, R], HandlerOptions):
    """A Python function that runs remotely, as `App.function` registers it."""

    _func: Callable[P, R]
    in_process: bool = False
    cron: str | None = None
    retries: int | None = None
    retry_policy: RetryPolicy | None = None
    retry_delay: float | None = None
    on_running: HookInput = ()
    on_success: HookInput = ()
    on_error: HookInput = ()
    on_retry: HookInput = ()
    on_failure: HookInput = ()
    on_finish: HookInput = ()
    inputs: SchemaInput = None
    outputs: SchemaInput = None
    _release_id: UUID | None = field(default=None, init=False, repr=False)

    def __post_init__(self) -> None:
        super().__post_init__()
        update_wrapper(self, self._func)
        self._retry_policy = retry_policy_config(
            self.retry_policy,
            retries=self.retries,
            retry_delay=self.retry_delay,
            default_retries=DEFAULT_FUNCTION_RETRIES,
        )
        self._definition = FunctionDefinition(self, self._func)

    def __call__(self, *args: P.args, **kwargs: P.kwargs) -> R:
        return self.local(*args, **kwargs)

    def prepare(self) -> str:
        """Upload the working tree and return the id of the release that runs it.

        Calls from this process run on that release until it is prepared again.
        """
        self._release_id = self._prepared().id
        return str(self._release_id)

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
        """`remote` for asyncio code."""
        return await to_thread(self.remote, *args, **kwargs)

    @overload
    def spawn(self, *args: P.args, **kwargs: P.kwargs) -> Call[R]: ...

    @overload
    def spawn(self, *args: Any, **kwargs: Any) -> Call[R]: ...

    def spawn(self, *args: Any, **kwargs: Any) -> Call[R]:
        """Submit one task and return its call without waiting for it.

        The task is detached: Ctrl-C while waiting on the call leaves it running,
        unlike `.remote()` and `.map()`. Ctrl-C during the submit cancels it.
        """
        caller = self._caller()
        return caller.spawn([self._input(caller, args, kwargs)])[0]

    @overload
    async def async_spawn(self, *args: P.args, **kwargs: P.kwargs) -> Call[R]: ...

    @overload
    async def async_spawn(self, *args: Any, **kwargs: Any) -> Call[R]: ...

    async def async_spawn(self, *args: Any, **kwargs: Any) -> Call[R]:
        """`spawn` for asyncio code."""
        return await to_thread(self.spawn, *args, **kwargs)

    def spawn_map(self, inputs: Sequence[Any]) -> list[Call[R]]:
        """Submit one task per input, in batches, and return the calls in input order."""
        if not inputs:
            return []
        caller, calls = self._map_calls(inputs)
        return caller.spawn(calls)

    @overload
    def map(
        self, inputs: Sequence[Any], *, return_exceptions: Literal[False] = False
    ) -> Iterator[R]: ...

    @overload
    def map(self, inputs: Sequence[Any], *, return_exceptions: bool) -> Iterator[R | Exception]: ...

    def map(self, inputs: Sequence[Any], *, return_exceptions: bool = False) -> Iterator[Any]:
        """Yield each input's value in input order.

        A failed task raises its error in its place and the other tasks run on;
        with `return_exceptions` its error is yielded there and the rest follow.
        Ctrl-C while waiting cancels the tasks whose values were not yielded.
        """
        if not inputs:
            return
        caller, calls = self._map_calls(inputs)
        yield from caller.map(calls, return_exceptions=return_exceptions)

    def _map_calls(self, inputs: Sequence[Any]) -> tuple[FunctionCaller[R], list[TaskInput]]:
        from lazycloud.session.calls import map_arguments

        caller = self._caller()
        return caller, [self._input(caller, map_arguments(value), {}) for value in inputs]

    def _read_result(self, value: Any) -> R:
        if self.outputs is not None:
            return value
        return result_reader(self._func)(value)

    def _input(
        self, caller: FunctionCaller[R], args: tuple[Any, ...], kwargs: Mapping[str, Any]
    ) -> TaskInput:
        encoded_args, encoded_kwargs = encode_arguments(self._func, args, kwargs, self.inputs)
        return caller.input(encoded_args, encoded_kwargs)

    def _caller(self) -> FunctionCaller[R]:
        from lazycloud.session.calls import FunctionCaller, called_release
        from lazycloud.terminal import sdk_terminal

        refuse_on_import("remote function invocation")
        client, workspace = self._session
        return FunctionCaller(
            client,
            workspace,
            self._app,
            self.name,
            read=self._read_result,
            release_id=called_release(
                self._definition, client=client, workspace=workspace, prepare=self._working_release
            ),
            terminal=sdk_terminal(),
        )

    def _working_release(self) -> UUID:
        if self._release_id is None:
            self._release_id = self._prepared().id
        return self._release_id

    @cached_property
    def _session(self) -> tuple[ApiClient, str]:
        return api_session(self._workspace)


class FunctionDefinition(HandlerDefinition[Function[..., Any]]):
    kind = DeploymentKind.Function

    def client_contract(self) -> ClientContract:
        return self.options._contract(self.kind)

    def workload_spec(self, *, source_sha256: str, image: BuiltImage) -> WorkloadSpec:
        options = self.options
        return self._handler_spec(
            source_sha256=source_sha256,
            image=image,
            retry_policy=retry_policy_spec(options._retry_policy),
            cron=options.cron or None,
            in_process=options.in_process or None,
        )


__all__ = ["Function", "TypedHandler"]
