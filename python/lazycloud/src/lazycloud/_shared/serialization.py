from __future__ import annotations

import contextlib
import dataclasses
import math
from collections.abc import Callable, Mapping
from collections.abc import Set as AbstractSet
from datetime import date, datetime, time
from decimal import Decimal
from enum import Enum
from functools import lru_cache
from pathlib import Path
from typing import Any, ClassVar, Protocol, TypeGuard
from uuid import UUID

from pydantic import (
    BaseModel,
    JsonValue,
    PydanticSchemaGenerationError,
    Secret,
    SecretBytes,
    SecretStr,
    TypeAdapter,
)
from pydantic.dataclasses import is_pydantic_dataclass
from pydantic_core import PydanticSerializationError

_SECRET_TYPES = (Secret, SecretBytes, SecretStr)


class _DataclassInstance(Protocol):
    __dataclass_fields__: ClassVar[dict[str, dataclasses.Field[object]]]


Reference = Callable[[object], JsonValue]


def no_reference(_: object) -> JsonValue:
    return None


def to_json_value(value: object, *, reference: Reference = no_reference) -> JsonValue:
    """`value` as JSON. What `reference` returns for a nested value, unless None, stands for it."""
    return _to_json_value(value, active=set(), reference=reference)


def _to_json_value(value: object, *, active: set[int], reference: Reference) -> JsonValue:
    if (replaced := reference(value)) is not None:
        return replaced
    if isinstance(value, _SECRET_TYPES):
        raise ValueError("secret-bearing values are not JSON serializable")
    if isinstance(value, Enum):
        return _to_json_value(value.value, active=active, reference=reference)
    if value is None or isinstance(value, str | bool | int):
        return value
    if isinstance(value, float):
        if not math.isfinite(value):
            raise ValueError("non-finite numbers are not JSON serializable")
        return value
    if isinstance(value, datetime | date | time):
        return value.isoformat()
    if isinstance(value, Path | UUID | Decimal):
        return str(value)
    if _is_set(value):
        return [_to_json_value(item, active=active, reference=reference) for item in value]
    if isinstance(value, BaseModel):
        _validate_pydantic_source(value, active=set())
        serialized: object = value.model_dump(mode="json", by_alias=True)
        return _to_json_value(serialized, active=active, reference=reference)
    if _is_dataclass_instance(value):
        return _convert_dataclass(value, active=active, reference=reference)
    if is_list(value):
        return _convert_sequence(value, active=active, reference=reference)
    if is_tuple(value):
        return _convert_sequence(value, active=active, reference=reference)
    if _is_mapping(value):
        return _convert_mapping(value, active=active, reference=reference)
    return _to_json_value(_pydantic_form(value), active=active, reference=reference)


def _pydantic_form(value: object) -> JsonValue:
    """The JSON a contract's schema promises for a type only Pydantic knows, such as a URL."""
    name = type(value).__name__
    if not isinstance(value, bytes | bytearray | memoryview):
        with contextlib.suppress(PydanticSchemaGenerationError, PydanticSerializationError):
            return _type_adapter(type(value)).dump_python(value, mode="json", by_alias=True)
    raise TypeError(
        f"{name} values have no JSON form; "
        "put a file in a volume and pass its path, or use JSON types"
    )


@lru_cache(maxsize=256)
def _type_adapter(value_type: type[object]) -> TypeAdapter[object]:
    return TypeAdapter(value_type)


def _validate_source_structure(value: object, *, active: set[int]) -> None:
    if isinstance(value, _SECRET_TYPES):
        raise ValueError("secret-bearing values are not JSON serializable")
    if isinstance(value, float) and not math.isfinite(value):
        raise ValueError("non-finite numbers are not JSON serializable")
    if isinstance(value, BaseModel):
        _validate_pydantic_source(value, active=active)
        return
    if _is_dataclass_instance(value):
        identity = _enter_container(value, active)
        try:
            for field in dataclasses.fields(value):
                field_value: object = getattr(value, field.name)
                _validate_source_structure(field_value, active=active)
        finally:
            active.remove(identity)
        return
    if is_list(value) or is_tuple(value) or _is_set(value):
        identity = _enter_container(value, active)
        try:
            for item in value:
                _validate_source_structure(item, active=active)
        finally:
            active.remove(identity)
        return
    if _is_mapping(value):
        identity = _enter_container(value, active)
        try:
            for item in value.values():
                _validate_source_structure(item, active=active)
        finally:
            active.remove(identity)


def _validate_pydantic_source(value: BaseModel, *, active: set[int]) -> None:
    identity = _enter_container(value, active)
    try:
        for field_name in type(value).model_fields:
            if field_name not in value.__dict__:
                continue
            field_value: object = value.__dict__[field_name]
            _validate_source_structure(field_value, active=active)
        extra: object = value.__pydantic_extra__
        if extra is not None:
            _validate_source_structure(extra, active=active)
        for field_name in type(value).model_computed_fields:
            computed_value: object = getattr(value, field_name)
            _validate_source_structure(computed_value, active=active)
    finally:
        active.remove(identity)


def _convert_dataclass(
    value: _DataclassInstance,
    *,
    active: set[int],
    reference: Reference,
) -> dict[str, JsonValue]:
    identity = _enter_container(value, active)
    try:
        converted: dict[str, JsonValue] = {}
        for field in dataclasses.fields(value):
            field_value: object = getattr(value, field.name)
            converted[field.name] = _to_json_value(field_value, active=active, reference=reference)
        for name, sent in _computed_fields(type(value)).items():
            converted[sent] = _to_json_value(
                getattr(value, name), active=active, reference=reference
            )
        return converted
    finally:
        active.remove(identity)


@lru_cache(maxsize=256)
def _computed_fields(dataclass: type[object]) -> dict[str, str]:
    if not is_pydantic_dataclass(dataclass):
        return {}
    computed: dict[str, Any] = vars(dataclass)["__pydantic_decorators__"].computed_fields
    return {name: field.info.alias or name for name, field in computed.items()}


def _convert_sequence(
    value: list[object] | tuple[object, ...],
    *,
    active: set[int],
    reference: Reference,
) -> list[JsonValue]:
    identity = _enter_container(value, active)
    try:
        return [_to_json_value(item, active=active, reference=reference) for item in value]
    finally:
        active.remove(identity)


def _convert_mapping(
    value: Mapping[object, object],
    *,
    active: set[int],
    reference: Reference,
) -> dict[str, JsonValue]:
    identity = _enter_container(value, active)
    try:
        converted: dict[str, JsonValue] = {}
        for key, item in value.items():
            name = _object_key(key)
            if name in converted:
                raise ValueError(f"two keys are both {name!r} in JSON")
            converted[name] = _to_json_value(item, active=active, reference=reference)
        return converted
    finally:
        active.remove(identity)


def _object_key(key: object) -> str:
    converted = to_json_value(key)
    if isinstance(converted, str):
        return converted
    if isinstance(converted, int) and not isinstance(converted, bool):
        return str(converted)
    raise ValueError(f"a {type(key).__name__} cannot be a key of a JSON object")


def _enter_container(value: object, active: set[int]) -> int:
    identity = id(value)
    if identity in active:
        raise ValueError("recursive values are not JSON serializable")
    active.add(identity)
    return identity


def is_list(value: object) -> TypeGuard[list[object]]:
    return isinstance(value, list)


def is_tuple(value: object) -> TypeGuard[tuple[object, ...]]:
    return isinstance(value, tuple)


def _is_set(value: object) -> TypeGuard[AbstractSet[object]]:
    return isinstance(value, AbstractSet)


def _is_mapping(value: object) -> TypeGuard[Mapping[object, object]]:
    return isinstance(value, Mapping)


def _is_dataclass_instance(value: object) -> TypeGuard[_DataclassInstance]:
    return dataclasses.is_dataclass(value) and not isinstance(value, type)


__all__ = ["is_list", "is_tuple", "to_json_value"]
