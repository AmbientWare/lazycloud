from __future__ import annotations

import inspect
from abc import ABC, abstractmethod
from collections.abc import Callable, Container
from functools import partial
from typing import Any, get_type_hints

from pydantic import PydanticSchemaGenerationError, TypeAdapter, ValidationError
from pydantic.json_schema import GenerateJsonSchema, JsonSchemaValue
from pydantic_core import core_schema

from lazycloud._shared.arguments import ArgumentError, QueryValue, read_argument, read_result
from lazycloud._shared.errors import InvalidInputError, rejected_values


class DecoratedCallable(ABC):
    _func: Callable[..., Any]


class DecoratedHandler(DecoratedCallable):
    @abstractmethod
    def _prepare(
        self, args: tuple[Any, ...], kwargs: dict[str, Any]
    ) -> tuple[tuple[Any, ...], dict[str, Any]]:
        """Read arguments that came as JSON as the types the function declares."""

    @abstractmethod
    def _answer(self, args: tuple[Any, ...], kwargs: dict[str, Any]) -> Any:
        """Call the function with prepared arguments, and prepare its result for JSON."""


class DecoratedApplication(DecoratedCallable):
    @abstractmethod
    def _serve(self, scope: Any, receive: Any, send: Any) -> Any:
        """Answer one ASGI connection."""


def undecorated(target: Callable[..., Any]) -> Callable[..., Any]:
    return target._func if isinstance(target, DecoratedCallable) else target


def bind_arguments(
    target: Callable[..., Any], args: tuple[Any, ...], kwargs: dict[str, Any]
) -> inspect.BoundArguments:
    try:
        return inspect.signature(target).bind(*args, **kwargs)
    except TypeError as exc:
        raise InvalidInputError(str(exc)) from None


def prepare_callable_arguments(
    target: Callable[..., Any],
    args: tuple[Any, ...],
    kwargs: dict[str, Any],
) -> tuple[tuple[Any, ...], dict[str, Any]]:
    bound = bind_arguments(target, args, kwargs)
    read_bound_arguments(target, bound)
    return bound.args, bound.kwargs


def read_bound_arguments(
    target: Callable[..., Any], bound: inspect.BoundArguments, *, described: Container[str] = ()
) -> None:
    hints = type_hints(target)
    for name, value in list(bound.arguments.items()):
        if name in described:
            continue
        read = argument_reader(name, hints.get(name, Any))
        kind = bound.signature.parameters[name].kind
        if kind is inspect.Parameter.VAR_POSITIONAL:
            bound.arguments[name] = tuple(read(item) for item in value)
        elif kind is inspect.Parameter.VAR_KEYWORD:
            bound.arguments[name] = {key: read(item) for key, item in value.items()}
        else:
            bound.arguments[name] = read(value)


def argument_reader(name: str, annotation: Any) -> Callable[[Any], Any]:
    if annotation is Any:
        return _untyped
    try:
        adapter = TypeAdapter(annotation)
    except PydanticSchemaGenerationError as exc:
        raise InvalidInputError(
            f"argument {name} is a {annotation!r}, which JSON cannot carry"
        ) from exc

    def read(value: Any) -> Any:
        if isinstance(value, QueryValue):
            value = value.read(adapter.json_schema(schema_generator=_QuerySchema))
        try:
            return read_argument(adapter, value)
        except ArgumentError as exc:
            path = ".".join((name, *exc.path))
            raise InvalidInputError(f"invalid argument {path}: {exc}") from None
        except ValidationError as exc:
            raise InvalidInputError(
                f"invalid argument {rejected_values(exc, within=name)}"
            ) from None

    return read


class _QuerySchema(GenerateJsonSchema):
    """A decimal is text here: a number would lose the digits a float does not hold."""

    def decimal_schema(self, schema: core_schema.DecimalSchema) -> JsonSchemaValue:
        return {"type": "string"}


def _untyped(value: Any) -> Any:
    return value.read({}) if isinstance(value, QueryValue) else value


def result_reader(target: Callable[..., Any]) -> Callable[[Any], Any]:
    """Turns the JSON a call answered with into the type `target` says it returns."""
    annotation = type_hints(target).get("return", Any)
    if annotation is Any:
        return unchanged
    try:
        adapter = TypeAdapter(annotation)
    except PydanticSchemaGenerationError:
        return unchanged
    return partial(read_result, adapter)


def unchanged(value: Any) -> Any:
    return value


def type_hints(target: Callable[..., Any]) -> dict[str, Any]:
    annotated = target if inspect.isroutine(target) else target.__call__
    if not getattr(annotated, "__annotations__", None):
        return {}
    return get_type_hints(annotated, include_extras=True)


__all__ = [
    "DecoratedApplication",
    "DecoratedCallable",
    "DecoratedHandler",
    "argument_reader",
    "bind_arguments",
    "prepare_callable_arguments",
    "read_bound_arguments",
    "result_reader",
    "type_hints",
    "unchanged",
    "undecorated",
]
