from __future__ import annotations

from pydantic import JsonValue, TypeAdapter

_JSON_VALUE = TypeAdapter[JsonValue](JsonValue)
_JSON_OBJECT = TypeAdapter(dict[str, JsonValue])


def validate_json_object(value: object) -> dict[str, JsonValue]:
    return _JSON_OBJECT.validate_python(value)


def parse_json_value(value: str | bytes | bytearray) -> JsonValue:
    return _JSON_VALUE.validate_json(value)


def parse_json_object(value: str | bytes | bytearray) -> dict[str, JsonValue]:
    return _JSON_OBJECT.validate_json(value)


__all__ = [
    "JsonValue",
    "parse_json_object",
    "parse_json_value",
    "validate_json_object",
]
