from __future__ import annotations

import inspect
from collections.abc import Callable
from functools import partial
from typing import Any, Protocol, get_type_hints, runtime_checkable

from pydantic import PydanticSchemaGenerationError, TypeAdapter, ValidationError

from lazycloud._shared.errors import InvalidInputError


@runtime_checkable
class InvocationHandler(Protocol):
    def invoke_arguments(self, args: tuple[Any, ...], kwargs: dict[str, Any]) -> Any: ...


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
    hints = _type_hints(target)
    for name, value in list(bound.arguments.items()):
        annotation = hints.get(name)
        if annotation is None or annotation is Any:
            continue
        try:
            adapter = TypeAdapter(annotation)
        except PydanticSchemaGenerationError as exc:
            raise InvalidInputError(
                f"argument {name} is a {annotation!r}, which JSON cannot carry"
            ) from exc
        parameter = bound.signature.parameters[name]
        try:
            if parameter.kind is inspect.Parameter.VAR_POSITIONAL:
                bound.arguments[name] = tuple(
                    adapter.validate_python(item, by_alias=True, by_name=True) for item in value
                )
            elif parameter.kind is inspect.Parameter.VAR_KEYWORD:
                bound.arguments[name] = {
                    key: adapter.validate_python(item, by_alias=True, by_name=True)
                    for key, item in value.items()
                }
            else:
                bound.arguments[name] = adapter.validate_python(value, by_alias=True, by_name=True)
        except ValidationError as exc:
            detail = "; ".join(error["msg"] for error in exc.errors(include_input=False))
            raise InvalidInputError(f"invalid argument {name}: {detail}") from None
    return bound.args, bound.kwargs


def result_reader(target: Callable[..., Any]) -> Callable[[Any], Any]:
    """Turns the JSON a call answered with into the type `target` says it returns."""
    annotation = _type_hints(target).get("return", Any)
    if annotation is Any:
        return _unchanged
    try:
        adapter = TypeAdapter(annotation)
    except PydanticSchemaGenerationError:
        return _unchanged
    return partial(adapter.validate_python, by_alias=True, by_name=True)


def _unchanged(value: Any) -> Any:
    return value


def _type_hints(target: Callable[..., Any]) -> dict[str, Any]:
    annotated = target if inspect.isroutine(target) else target.__call__
    if not getattr(annotated, "__annotations__", None):
        return {}
    return get_type_hints(annotated, include_extras=True)


__all__ = ["InvocationHandler", "bind_arguments", "prepare_callable_arguments", "result_reader"]
