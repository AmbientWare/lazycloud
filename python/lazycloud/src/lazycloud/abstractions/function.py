from __future__ import annotations

from collections.abc import Callable, Iterator, Mapping, Sequence
from dataclasses import dataclass
from functools import update_wrapper
from typing import TYPE_CHECKING, Any, Generic, Literal, ParamSpec, TypeVar, overload

from lazycloud._invocation import encode_arguments, prepare_arguments, serialize_result
from lazycloud._shared.callables import DecoratedHandler, result_reader
from lazycloud._shared.deployment_records import DEFAULT_FUNCTION_RETRIES
from lazycloud._shared.deployments import DeploymentKind
from lazycloud.abstractions.deployable import Preparable, Previewable
from lazycloud.abstractions.metadata import (
    HandlerDefinition,
    HandlerOptions,
    HookInput,
    SchemaInput,
    retry_policy_config,
    retry_policy_spec,
)
from lazycloud.abstractions.options import RetryPolicy
from lazycloud.aio import to_thread
from lazycloud.env import refuse_on_import
from lazycloud.exceptions import ProgramError
from lazycloud.programs import located

if TYPE_CHECKING:
    from lazycloud.abstractions.image import BuiltImage
    from lazycloud.contracts.api import ClientContract, TaskInput, WorkloadSpec
    from lazycloud.session.calls import FunctionCaller
    from lazycloud.session.task import Call

P = ParamSpec("P")
R = TypeVar("R")


class TypedHandler(DecoratedHandler, Generic[P, R]):
    _func: Callable[P, R]
    inputs: SchemaInput
    outputs: SchemaInput
    _defined_at: str

    def local(self, /, *args: P.args, **kwargs: P.kwargs) -> R:
        """Run the function in this process."""
        if self.inputs is None:
            return serialize_result(self._func, self._func(*args, **kwargs), self.outputs)
        return self._answer(*self._prepare(args, kwargs))

    def _prepare(
        self, args: tuple[Any, ...], kwargs: dict[str, Any]
    ) -> tuple[tuple[Any, ...], dict[str, Any]]:
        return prepare_arguments(self._func, args, kwargs, self.inputs)

    def _answer(self, args: tuple[Any, ...], kwargs: dict[str, Any]) -> R:
        return serialize_result(self._func, self._func(*args, **kwargs), self.outputs)

    def _contract(self, kind: DeploymentKind) -> ClientContract:
        from lazycloud.client_contracts import build_client_contract

        try:
            return build_client_contract(
                self._func, kind=kind, inputs=self.inputs, outputs=self.outputs
            )
        except ProgramError as exc:
            raise ProgramError(located(self._defined_at, str(exc)), hint=exc.hint) from exc


@dataclass(kw_only=True, eq=False)
class Function(Preparable, Previewable, TypedHandler[P, R], HandlerOptions):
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

    def __call__(self, /, *args: P.args, **kwargs: P.kwargs) -> R:
        return self.local(*args, **kwargs)

    def remote(self, /, *args: P.args, **kwargs: P.kwargs) -> R:
        """Run one task remotely, print its output as it arrives and return its value.

        From a laptop the call runs the working tree, which is uploaded on the
        first call. A failed task raises RemoteTaskError. A
        dropped connection resumes following the task; Ctrl-C, or a connection
        that cannot be restored, cancels it.
        """
        encoded_args, encoded_kwargs = self._encoded(args, kwargs)
        caller = self._caller()
        return caller.run(caller.input(encoded_args, encoded_kwargs))

    async def async_remote(self, /, *args: P.args, **kwargs: P.kwargs) -> R:
        """`remote` for asyncio code. Cancelling it cancels the task."""
        return await to_thread(self.remote, *args, **kwargs)

    @overload
    def spawn(self, /, *args: P.args, **kwargs: P.kwargs) -> Call[R]: ...

    @overload
    def spawn(self, /, *args: Any, **kwargs: Any) -> Call[R]: ...

    def spawn(self, /, *args: Any, **kwargs: Any) -> Call[R]:
        """Submit one task and return its call without waiting for it.

        The task is detached: Ctrl-C while waiting on the call leaves it running,
        unlike `.remote()` and `.map()`. Ctrl-C during the submit cancels it.
        """
        encoded_args, encoded_kwargs = self._encoded(args, kwargs)
        caller = self._caller()
        return caller.spawn([caller.input(encoded_args, encoded_kwargs)])[0]

    @overload
    async def async_spawn(self, /, *args: P.args, **kwargs: P.kwargs) -> Call[R]: ...

    @overload
    async def async_spawn(self, /, *args: Any, **kwargs: Any) -> Call[R]: ...

    async def async_spawn(self, /, *args: Any, **kwargs: Any) -> Call[R]:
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

        encoded = [self._encoded(map_arguments(value), {}) for value in inputs]
        caller = self._caller()
        return caller, [caller.input(args, kwargs) for args, kwargs in encoded]

    def _read_result(self, value: Any) -> R:
        if self.outputs is not None:
            return value
        return result_reader(self._func)(value)

    def _encoded(
        self, args: tuple[Any, ...], kwargs: Mapping[str, Any]
    ) -> tuple[tuple[Any, ...], dict[str, Any]]:
        return encode_arguments(self._func, args, kwargs, self.inputs)

    def _caller(self) -> FunctionCaller[R]:
        from lazycloud.session.calls import FunctionCaller, called_release
        from lazycloud.terminal import sdk_terminal

        refuse_on_import("a remote call")
        client, workspace = self._connection.session(self._workspace)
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


class FunctionDefinition(HandlerDefinition[Function[..., Any]]):
    kind = DeploymentKind.function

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
