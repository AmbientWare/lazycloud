from __future__ import annotations

import json
import math
import re
from collections.abc import Callable, Iterable, Iterator, Mapping, Sequence
from contextlib import suppress
from dataclasses import dataclass
from enum import Enum
from typing import Any, NoReturn, cast

from pydantic import TypeAdapter
from pydantic_core import from_json

_NUMBER = re.compile(r"-?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?")
_DATE = re.compile(r"[0-9]{4}-[0-9]{2}-[0-9]{2}")
_DATE_TIME = re.compile(
    r"[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]+)?(Z|[+-][0-9]{2}:[0-9]{2})?"
)
_BOOLEANS = {
    **dict.fromkeys(("1", "t", "T", "TRUE", "true", "True"), True),
    **dict.fromkeys(("0", "f", "F", "FALSE", "false", "False"), False),
}
_ANY: Mapping[str, Any] = {"type": "any"}
_JSON_TYPES: dict[str, frozenset[type]] = {
    "string": frozenset({str}),
    "integer": frozenset({int}),
    "number": frozenset({int, float}),
    "boolean": frozenset({bool}),
    "null": frozenset({type(None)}),
    "array": frozenset({list}),
    "object": frozenset({dict}),
}

_Schema = Mapping[str, Any]


class ArgumentError(ValueError):
    def __init__(self, message: str) -> None:
        self.path: list[str] = []
        super().__init__(message)


@dataclass(frozen=True, slots=True)
class QueryValue:
    values: tuple[str, ...]

    def read(self, schema: _Schema) -> Any:
        return _query(schema, schema.get("$defs", {}), self.values)


def read_written(schema: _Schema, text: str) -> Any:
    leaves = list(_leaves(schema, schema.get("$defs", {})))
    with suppress(ValueError):
        value = parse_json(text)
        if isinstance(value, str) or any(_takes(leaf, value) for leaf in leaves):
            return value
    read = _from_text(leaves, text)
    return text if read is None else read


def parse_json(data: str | bytes | bytearray) -> Any:
    from_json(data, allow_inf_nan=False)
    return json.loads(data, object_pairs_hook=_object, parse_float=_finite)


def read_argument(adapter: TypeAdapter[Any], value: Any) -> Any:
    schema = cast("_Schema", adapter.core_schema)
    return _validated(adapter, _Reader(coerces=True).fit(schema, value, strict=False))


def read_result(adapter: TypeAdapter[Any], value: Any) -> Any:
    schema = cast("_Schema", adapter.core_schema)
    return _validated(adapter, _Reader(coerces=False).fit(schema, value, strict=False))


def _validated(adapter: TypeAdapter[Any], value: Any) -> Any:
    """A strict type takes a date or a UUID as text only from JSON itself."""
    return adapter.validate_json(json.dumps(value), by_alias=True, by_name=True)


class _Reader:
    """Rewrites a value sent as JSON to what Pydantic reads its type from.

    A value holds what its type computes, which the type itself takes no more
    than it takes a member it does not have. A reader that `coerces` also sees
    to it that Pydantic, which takes more spellings, sees only the shared ones.
    """

    def __init__(self, *, coerces: bool) -> None:
        self._coerces = coerces
        self._definitions: dict[str, _Schema] = {}

    def fit(self, schema: _Schema, value: Any, *, strict: bool) -> Any:
        strict = schema.get("strict", strict)
        match schema["type"]:
            case "definitions":
                self._definitions.update((item["ref"], item) for item in schema["definitions"])
                return self.fit(schema["schema"], value, strict=strict)
            case "definition-ref":
                known = self._definitions.get(schema["schema_ref"], _ANY)
                return self.fit(known, value, strict=strict)
            case "model" | "dataclass":
                strict = schema.get("config", {}).get("strict", strict)
                return self.fit(schema["schema"], value, strict=strict)
            case "default" | "function-after" | "custom-error":
                return self.fit(schema["schema"], value, strict=strict)
            case "nullable":
                return None if value is None else self.fit(schema["schema"], value, strict=strict)
            case "json-or-python":
                return self.fit(schema["json_schema"], value, strict=strict)
            case "lax-or-strict":
                chosen = schema["strict_schema" if strict else "lax_schema"]
                return self.fit(chosen, value, strict=strict)
            case "chain":
                return self.fit(schema["steps"][0], value, strict=strict)
            case "union":
                return self._union(schema, value, strict)
            case "tagged-union":
                return self._tagged(schema, value, strict)
            case "model-fields" | "typed-dict":
                given = _without_computed(schema, schema["fields"].items(), value)
                return self._members(schema["fields"].items(), given, strict)
            case "dataclass-args" | "named-tuple":
                fields = [(item["name"], item) for item in schema["fields"]]
                return self._members(fields, _without_computed(schema, fields, value), strict)
            case "call":
                return self.fit(schema["arguments_schema"], value, strict=strict)
            case "arguments":
                fields = [(item["name"], item) for item in schema["arguments_schema"]]
                return self._members(fields, value, strict)
            case "list" | "set" | "frozenset" | "deque" | "generator":
                return self._items(schema.get("items_schema", _ANY), value, strict)
            case "tuple":
                return self._tuple(schema, value, strict)
            case "dict":
                return self._dict(schema, value, strict)
            case "json":
                return value if value is None or isinstance(value, str) else json.dumps(value)
            case "literal" | "enum" | "int" | "float" | "decimal" | "bool" if not self._coerces:
                return value
            case "date" | "datetime" if not self._coerces:
                return value
            case "int" | "float" | "decimal" | "bool" as kind:
                return value if strict else _SCALARS[kind](value)
            case "literal":
                return _one_of(schema["expected"], value)
            case "enum":
                return _one_of([member.value for member in schema["members"]], value)
            case "date":
                return _date(value)
            case "datetime":
                return _date_time(value, naive=schema.get("tz_constraint") == "naive")
            case _:
                return value

    def _union(self, schema: _Schema, value: Any, strict: bool) -> Any:
        fitted: list[Any] = []
        refused: ArgumentError | None = None
        for choice in schema["choices"]:
            option = cast("_Schema", choice[0] if isinstance(choice, tuple) else choice)
            try:
                fitted.append(self.fit(option, value, strict=strict))
            except ArgumentError as exc:
                refused = refused or exc
        if not fitted:
            raise refused or ArgumentError("Input matches none of the allowed types")
        return value if any(item is value for item in fitted) else fitted[0]

    def _tagged(self, schema: _Schema, value: Any, strict: bool) -> Any:
        tag = _tag(schema["discriminator"], value)
        choice = schema["choices"].get(tag) if isinstance(tag, str | int) else None
        return value if choice is None else self.fit(choice, value, strict=strict)

    def _members(self, fields: Iterable[tuple[str, _Schema]], value: Any, strict: bool) -> Any:
        fields = list(fields)
        if isinstance(value, list):
            items = cast("list[Any]", value)
            pairs = zip(fields, items, strict=False)
            fitted = [self._at(name, f["schema"], item, strict) for (name, f), item in pairs]
            return _kept(items, [*fitted, *items[len(fitted) :]])
        if not isinstance(value, dict):
            return value
        given = cast("dict[str, Any]", value)
        members = dict(given)
        for name, member in fields:
            for key in _accepted(name, member):
                if key in members:
                    members[key] = self._at(key, member["schema"], members[key], strict)
        unchanged = all(members[key] is item for key, item in given.items())
        return given if unchanged else members

    def _items(self, item: _Schema, value: Any, strict: bool) -> Any:
        if not isinstance(value, list):
            return value
        items = cast("list[Any]", value)
        if set(map(type, items)) <= _NATIVE.get(item["type"], frozenset()):
            return items
        return _kept(items, [self._at(str(n), item, v, strict) for n, v in enumerate(items)])

    def _tuple(self, schema: _Schema, value: Any, strict: bool) -> Any:
        if not isinstance(value, list):
            return value
        items = cast("list[Any]", value)
        schemas = list(schema["items_schema"])
        variadic = schema.get("variadic_item_index")
        if variadic is not None:
            repeated = max(len(items) - len(schemas) + 1, 0)
            schemas[variadic : variadic + 1] = [schemas[variadic]] * repeated
        schemas += [_ANY] * (len(items) - len(schemas))
        pairs = enumerate(zip(schemas, items, strict=False))
        return _kept(items, [self._at(str(n), item, v, strict) for n, (item, v) in pairs])

    def _dict(self, schema: _Schema, value: Any, strict: bool) -> Any:
        if not isinstance(value, dict):
            return value
        members = cast("dict[str, Any]", value)
        keys, values = schema.get("keys_schema", _ANY), schema.get("values_schema", _ANY)
        for key in members:
            self._at(key, keys, key, strict)
        fitted = {key: self._at(key, values, item, strict) for key, item in members.items()}
        return members if all(fitted[key] is item for key, item in members.items()) else fitted

    def _at(self, step: str, schema: _Schema, value: Any, strict: bool) -> Any:
        try:
            return self.fit(schema, value, strict=strict)
        except ArgumentError as exc:
            exc.path.insert(0, step)
            raise


def _accepted(name: str, member: _Schema) -> set[str]:
    return {name, *_keys(member.get("validation_alias", member.get("alias")))}


def _keys(alias: str | list[Any] | None) -> list[str]:
    if alias is None or isinstance(alias, str):
        return [] if alias is None else [alias]
    # One path is a list of steps, and several are a list of those.
    paths = cast("list[list[Any]]", alias if isinstance(alias[0], list) else [alias])
    return [path[0] for path in paths if len(path) == 1]


def _tag(discriminator: str | list[Any] | Callable[[Any], Any], value: Any) -> Any:
    if callable(discriminator):
        return discriminator(value)
    if not isinstance(value, dict):
        return None
    members = cast("dict[str, Any]", value)
    return next((members[key] for key in _keys(discriminator) if key in members), None)


def _without_computed(schema: _Schema, fields: Iterable[tuple[str, _Schema]], value: Any) -> Any:
    computed: set[str] = set()
    for item in schema.get("computed_fields", ()):
        computed |= {item["property_name"], item.get("alias", item["property_name"])}
    for name, member in fields:
        computed -= _accepted(name, member)
    if not computed or not isinstance(value, dict):
        return value
    given = cast("dict[str, Any]", value)
    if computed.isdisjoint(given):
        return given
    return {key: item for key, item in given.items() if key not in computed}


_NATIVE: dict[str, frozenset[type]] = {
    "int": frozenset({int}),
    "float": frozenset({int, float}),
    "bool": frozenset({bool}),
    "str": frozenset({str}),
}


def _kept(before: list[Any], after: list[Any]) -> list[Any]:
    same = len(before) == len(after) and all(a is b for a, b in zip(before, after, strict=True))
    return before if same else after


def _query(schema: _Schema, definitions: _Schema, values: Sequence[str]) -> Any:
    leaves = list(_leaves(schema, definitions))
    if len(values) == 1 and (read := _from_text(leaves, values[0])) is not None:
        return read
    array = next((leaf for leaf in leaves if _takes(leaf, [])), None)
    if array is None:
        return values[0] if len(values) == 1 else list(values)
    first = array.get("prefixItems", [])
    items = [*first, *[array.get("items", {})] * (len(values) - len(first))]
    return [_query(item, definitions, (v,)) for item, v in zip(items, values, strict=False)]


def _leaves(schema: _Schema, definitions: _Schema) -> Iterator[_Schema]:
    if reference := schema.get("$ref"):
        yield from _leaves(definitions[reference.removeprefix("#/$defs/")], definitions)
    elif choices := schema.get("anyOf") or schema.get("oneOf"):
        for choice in choices:
            yield from _leaves(choice, definitions)
    elif isinstance(schema.get("type"), list):
        for kind in schema["type"]:
            yield {**schema, "type": kind}
    else:
        yield schema


def _constants(leaf: _Schema) -> list[Any] | None:
    return [leaf["const"]] if "const" in leaf else leaf.get("enum")


def _takes(leaf: _Schema, value: Any) -> bool:
    if (constants := _constants(leaf)) is not None:
        return any(type(item) is type(value) for item in constants)
    return "type" not in leaf or type(value) in _JSON_TYPES[leaf["type"]]


def _from_text(leaves: Iterable[_Schema], text: str) -> float | str | None:
    read = (value for leaf in leaves if (value := _scalar(leaf, text)) is not None)
    return min(
        read, key=lambda value: (isinstance(value, bool), isinstance(value, str)), default=None
    )


def _scalar(leaf: _Schema, text: str) -> float | str | None:
    if (constants := _constants(leaf)) is not None:
        value = _one_of(constants, text)
        return value if value in constants else None
    match leaf.get("type"):
        case None:
            number = _number(text)
            return text if number is None else number
        case "string":
            return text
        case "boolean":
            return _BOOLEANS.get(text.strip())
        case "number":
            return _number(text)
        case "integer":
            number = _number(text)
            return int(number) if number is not None and number == int(number) else None
        case _:
            return None


def _number(text: str) -> int | float | None:
    text = text.strip()
    found = _NUMBER.fullmatch(text)
    if found is None:
        return None
    try:
        return int(text) if found[2] is None and found[3] is None else _finite(text)
    except ValueError:
        return None


def _finite(text: str) -> float:
    number = float(text)
    if not math.isfinite(number):
        raise ValueError(f"{text} is too large")
    return number


def _object(pairs: list[tuple[str, Any]]) -> dict[str, Any]:
    members = dict(pairs)
    if len(members) != len(pairs):
        raise ValueError("an object repeats a key")
    return members


def _refuse(kind: str) -> NoReturn:
    raise ArgumentError(f"Input should be a valid {kind}")


def _integer(value: Any) -> Any:
    number = _number(value) if isinstance(value, str) else value
    if isinstance(number, float) and number.is_integer():
        return int(number)
    return number if type(number) is int or value is None else _refuse("integer")


def _float(value: Any) -> Any:
    number = _number(value) if isinstance(value, str) else value
    return number if type(number) in (int, float) or value is None else _refuse("number")


def _decimal(value: Any) -> Any:
    _float(value)
    return value.strip() if isinstance(value, str) else value


def _boolean(value: Any) -> Any:
    if isinstance(value, bool) or value is None:
        return value
    if type(value) is int:
        value = str(value)
    if isinstance(value, str) and (read := _BOOLEANS.get(value.strip())) is not None:
        return read
    return _refuse("boolean")


def _date(value: Any) -> Any:
    if value is None or (isinstance(value, str) and _DATE.fullmatch(value)):
        return value
    return _refuse("date")


def _date_time(value: Any, *, naive: bool) -> Any:
    if value is None:
        return value
    found = _DATE_TIME.fullmatch(value) if isinstance(value, str) else None
    if found is None or (found[2] is None) is not naive:
        _refuse("datetime" if naive else "datetime with an offset, such as 2024-01-02T03:04:05Z")
    return value


_SCALARS: dict[str, Callable[[Any], Any]] = {
    "int": _integer,
    "float": _float,
    "decimal": _decimal,
    "bool": _boolean,
}


def _one_of(allowed: Iterable[Any], value: Any) -> Any:
    allowed = [item.value if isinstance(item, Enum) else item for item in allowed]
    if not isinstance(value, str) or value in allowed:
        return value
    for read in (_number(value), _BOOLEANS.get(value.strip())):
        if read is not None and any(type(item) is type(read) and item == read for item in allowed):
            return read
    return value


__all__ = [
    "ArgumentError",
    "QueryValue",
    "parse_json",
    "read_argument",
    "read_result",
    "read_written",
]
