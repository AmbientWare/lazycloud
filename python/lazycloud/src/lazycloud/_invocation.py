from __future__ import annotations

import inspect
from collections.abc import Callable, Mapping
from typing import Any

from pydantic import TypeAdapter
from pydantic import ValidationError as PydanticValidationError

from lazycloud._shared.arguments import QueryValue
from lazycloud._shared.callables import (
    bind_arguments,
    prepare_callable_arguments,
    read_bound_arguments,
)
from lazycloud._shared.errors import InvalidInputError, rejected_values
from lazycloud.abstractions.metadata import SchemaInput, schema_metadata
from lazycloud.schema import File, OutputValidationError, Schema, SchemaField, ValidationError

_FIELD_SCHEMAS: dict[str, dict[str, str]] = {
    "string": {"type": "string"},
    "integer": {"type": "integer"},
    "number": {"type": "number"},
    "boolean": {"type": "boolean"},
    "file": {"type": "string"},
    "image": {"type": "string"},
}


def serialize_result(target: Callable[..., Any], value: Any, outputs: SchemaInput) -> Any:
    if outputs is None:
        return value
    if inspect.isawaitable(value):
        return _serialize_awaited_result(target, value, outputs)
    schema = _output_schema(outputs)
    try:
        if isinstance(value, Mapping):
            values = TypeAdapter[dict[str, Any]](dict[str, Any]).validate_python(value)
            return schema.dump(values)
        if (
            len(schema.fields) == 1
            and inspect.signature(target).return_annotation is not inspect.Signature.empty
        ):
            name = next(iter(schema.fields))
            return schema.dump({name: value})[name]
        raise ValidationError("expected an object matching the output schema")
    except ValidationError as exc:
        raise OutputValidationError(f"invalid output: {exc}") from None
    except PydanticValidationError as exc:
        raise OutputValidationError(f"invalid output: {rejected_values(exc)}") from None


def _output_schema(outputs: SchemaInput) -> Schema:
    return outputs if isinstance(outputs, Schema) else Schema.from_dict(schema_metadata(outputs))


def refuse_file_outputs(outputs: SchemaInput) -> None:
    if any(_holds_file(field) for field in _output_schema(outputs).fields.values()):
        raise ValueError(
            "a File in a result is saved as an artifact of its task, "
            "and only a function has one; return bytes or a URL"
        )


def _holds_file(field: SchemaField) -> bool:
    return isinstance(field, File) or any(_holds_file(nested) for nested in field.fields.values())


async def _serialize_awaited_result(
    target: Callable[..., Any], value: Any, outputs: SchemaInput
) -> Any:
    return serialize_result(target, await value, outputs)


def encode_arguments(
    target: Callable[..., Any],
    args: tuple[Any, ...],
    kwargs: Mapping[str, Any],
    inputs: SchemaInput,
) -> tuple[tuple[Any, ...], dict[str, Any]]:
    if inputs is None:
        return args, dict(kwargs)
    schema = inputs if isinstance(inputs, Schema) else Schema.from_dict(schema_metadata(inputs))
    bound = inspect.signature(target).bind_partial(*args, **kwargs)
    try:
        bound.arguments.update(schema.encode_input(bound.arguments))
    except ValidationError as exc:
        raise InvalidInputError(f"invalid argument {exc}") from None
    return bound.args, bound.kwargs


def prepare_arguments(
    target: Callable[..., Any],
    args: tuple[Any, ...],
    kwargs: dict[str, Any],
    inputs: SchemaInput,
) -> tuple[tuple[Any, ...], dict[str, Any]]:
    if inputs is None:
        return prepare_callable_arguments(target, args, kwargs)
    schema = inputs if isinstance(inputs, Schema) else Schema.from_dict(schema_metadata(inputs))
    bound = bind_arguments(target, args, kwargs)
    read_bound_arguments(target, bound, described=schema.fields)
    left_out = {
        name
        for name, parameter in bound.signature.parameters.items()
        if name not in bound.arguments and parameter.default is None
    }
    bound.apply_defaults()
    fields = {name: field for name, field in schema.fields.items() if name not in left_out}
    for name, field in fields.items():
        value = bound.arguments.get(name)
        if isinstance(value, QueryValue):
            bound.arguments[name] = value.read(_FIELD_SCHEMAS.get(field.type, {}))
    try:
        bound.arguments.update(Schema(fields).validate(bound.arguments))
    except ValidationError as exc:
        raise InvalidInputError(f"invalid argument {exc}", lasting=exc.lasting) from None
    return bound.args, bound.kwargs
