"""The types a JSON Schema describes, for each writer to name in its language."""

from __future__ import annotations

import json
from collections.abc import Iterable, Mapping
from dataclasses import dataclass, field
from enum import StrEnum
from typing import TypeAlias

from lazycloud.contracts.api import ClientContract, ParameterKind
from lazycloud.exceptions import SdkError
from lazycloud.json_contracts import JsonValue, validate_json_object

_DEFINITIONS = "#/$defs/"
_ANNOTATIONS = frozenset({"title", "description", "default", "examples", "deprecated"})


class ClientGenerationError(SdkError):
    pass


class ScalarKind(StrEnum):
    any = "any"
    null = "null"
    text = "text"
    binary = "binary"
    integer = "integer"
    number = "number"
    boolean = "boolean"


@dataclass(frozen=True, slots=True)
class Scalar:
    kind: ScalarKind
    format: str = ""


@dataclass(frozen=True, slots=True)
class TypeName:
    """What a type is called where it is declared, or `given` false and a word for its place."""

    text: str
    given: bool = False


@dataclass(frozen=True, slots=True)
class Choice:
    """One of a few strings, integers or booleans."""

    name: TypeName
    values: tuple[str | int, ...]


@dataclass(frozen=True, slots=True)
class ListOf:
    item: SchemaType
    unique: bool = False
    length: int | None = None


@dataclass(frozen=True, slots=True)
class TupleOf:
    items: tuple[SchemaType, ...]


@dataclass(frozen=True, slots=True)
class MapOf:
    value: SchemaType


@dataclass(frozen=True, slots=True)
class Union:
    options: tuple[SchemaType, ...]


@dataclass(eq=False, slots=True)
class Model:
    """An object with named members. One that contains itself is the same Model again."""

    name: TypeName
    description: str
    members: tuple[Member, ...] = ()
    closed: bool = False
    # The type of members it does not name, when the schema says it takes some.
    others: SchemaType | None = None


SchemaType: TypeAlias = Scalar | Choice | ListOf | TupleOf | MapOf | Union | Model

ANY = Scalar(ScalarKind.any)
NULL = Scalar(ScalarKind.null)


@dataclass(frozen=True, slots=True)
class Member:
    """A member of an object, or a parameter of a call."""

    name: str
    type: SchemaType
    required: bool
    default: JsonValue = None
    has_default: bool = False
    description: str = ""


@dataclass(frozen=True, slots=True)
class Parameter:
    member: Member
    kind: ParameterKind


@dataclass(frozen=True, slots=True)
class Signature:
    parameters: tuple[Parameter, ...]
    # None when the workload does not say what it returns.
    returns: SchemaType | None


def without_null(schema: SchemaType) -> tuple[SchemaType, bool]:
    """The type of what is not null, and whether null is allowed."""
    if not isinstance(schema, Union) or NULL not in schema.options:
        return schema, schema == NULL
    options = tuple(option for option in schema.options if option != NULL)
    return (options[0] if len(options) == 1 else Union(options)), True


@dataclass(slots=True)
class SchemaReader:
    """Reads schemas into types, giving objects with one definition one Model."""

    models: list[Model] = field(default_factory=list)
    _known: dict[str, Model] = field(default_factory=dict)

    def signature(self, contract: ClientContract) -> Signature:
        parameters = tuple(
            Parameter(
                Member(
                    name=parameter.name,
                    type=self.read(parameter.json_schema, parameter.name),
                    required=parameter.required,
                    default=None if parameter.required else parameter.default,
                    has_default=not parameter.required,
                    description=_text(parameter.json_schema.get("description")),
                ),
                parameter.kind,
            )
            for parameter in contract.parameters
        )
        returns = contract.return_schema
        return Signature(parameters, self.read(returns, "output") if returns else None)

    def read(self, schema: Mapping[str, JsonValue], place: str) -> SchemaType:
        """`place` names an object or enum whose schema gives it no name of its own."""
        root = validate_json_object(schema)
        return self._read(root, _objects(root.get("$defs")), TypeName(place), frozenset())

    def _read(
        self,
        schema: dict[str, JsonValue],
        definitions: dict[str, dict[str, JsonValue]],
        name: TypeName,
        resolving: frozenset[str],
    ) -> SchemaType:
        def read(part: JsonValue, place: TypeName = name) -> SchemaType:
            if not isinstance(part, dict):
                return ANY
            return self._read(part, definitions, place, resolving)

        reference = schema.get("$ref")
        if isinstance(reference, str):
            if reference in resolving:
                # A type made of itself, such as any JSON value, has no name to refer to.
                return ANY
            return self._read(
                _definition(reference, definitions),
                definitions,
                TypeName(reference.removeprefix(_DEFINITIONS), given=True),
                resolving | {reference},
            )
        title = schema.get("title")
        if isinstance(title, str) and title:
            name = TypeName(title, given=True)
        parts = schema.get("allOf")
        if isinstance(parts, list):
            if len(parts) == 1 and schema.keys() <= {"allOf", *_ANNOTATIONS}:
                return read(parts[0])
            return read(_merged(schema, parts, definitions))
        if "not" in schema:
            raise ClientGenerationError("typed packages do not support schemas with 'not'")
        if isinstance(schema.get("properties"), dict):
            return self._model(schema, definitions, name)
        if "const" in schema:
            return _choice([schema["const"]], name)
        values = schema.get("enum")
        if isinstance(values, list) and values:
            return _choice(values, name)
        for union in ("anyOf", "oneOf"):
            options = schema.get(union)
            if isinstance(options, list):
                return _union(read(option) for option in options)
        kind = schema.get("type")
        if isinstance(kind, list):
            return _union(read({**schema, "type": item}) for item in kind)
        nested = TypeName(f"{name.text}_item", name.given)
        match kind:
            case "null":
                return NULL
            case "integer" | "number" | "boolean":
                return Scalar(ScalarKind(kind))
            case "string":
                format_name = _text(schema.get("format"))
                if format_name == "binary":
                    return Scalar(ScalarKind.binary)
                return Scalar(ScalarKind.text, format_name)
            case "array":
                items = schema.get("prefixItems")
                if isinstance(items, list) and items:
                    return TupleOf(tuple(read(item, nested) for item in items))
                shortest, longest = schema.get("minItems"), schema.get("maxItems")
                return ListOf(
                    read(schema.get("items"), nested),
                    unique=schema.get("uniqueItems") is True,
                    length=longest if isinstance(longest, int) and shortest == longest else None,
                )
            case "object":
                return MapOf(read(schema.get("additionalProperties"), nested))
            case _:
                return ANY

    def _model(
        self,
        schema: dict[str, JsonValue],
        definitions: dict[str, dict[str, JsonValue]],
        name: TypeName,
    ) -> Model:
        key = _identity(schema, definitions, name)
        if key in self._known:
            return self._known[key]
        model = Model(name, _text(schema.get("description")))
        self._known[key] = model
        self.models.append(model)
        required = schema.get("required")
        names = required if isinstance(required, list) else []
        model.members = tuple(
            Member(
                name=member,
                type=self._read(declared, definitions, TypeName(member), frozenset()),
                required=member in names,
                default=declared.get("default"),
                has_default="default" in declared,
                description=_text(declared.get("description")),
            )
            for member, declared in _objects(schema.get("properties")).items()
        )
        others = schema.get("additionalProperties")
        model.closed = others is False
        if isinstance(others, dict):
            place = TypeName(f"{name.text}_item", name.given)
            model.others = self._read(others, definitions, place, frozenset())
        elif others is True:
            model.others = ANY
        return model


def _text(value: JsonValue) -> str:
    return value.strip() if isinstance(value, str) else ""


def _objects(value: JsonValue) -> dict[str, dict[str, JsonValue]]:
    if not isinstance(value, dict):
        return {}
    return {name: item for name, item in value.items() if isinstance(item, dict)}


def _definition(
    reference: str, definitions: dict[str, dict[str, JsonValue]]
) -> dict[str, JsonValue]:
    name = reference.removeprefix(_DEFINITIONS).replace("~1", "/").replace("~0", "~")
    if not reference.startswith(_DEFINITIONS) or name not in definitions:
        raise ClientGenerationError(f"unresolved schema reference: {reference}")
    return definitions[name]


def _choice(values: list[JsonValue], name: TypeName) -> SchemaType:
    named = [value for value in values if isinstance(value, str | int)]
    options: list[SchemaType] = [Choice(name, tuple(named))] if named else []
    if None in values:
        options.append(NULL)
    if any(isinstance(value, float) for value in values):
        options.append(Scalar(ScalarKind.number))
    if any(isinstance(value, dict | list) for value in values):
        options.append(ANY)
    return _union(options)


def _union(options: Iterable[SchemaType]) -> SchemaType:
    distinct: list[SchemaType] = []
    for option in options:
        for part in option.options if isinstance(option, Union) else (option,):
            if part not in distinct:
                distinct.append(part)
    if not distinct:
        return ANY
    return distinct[0] if len(distinct) == 1 else Union(tuple(distinct))


def _merged(
    schema: dict[str, JsonValue],
    parts: list[JsonValue],
    definitions: dict[str, dict[str, JsonValue]],
) -> dict[str, JsonValue]:
    """One schema that says what a schema and its `allOf` parts say together."""
    merged = {key: value for key, value in schema.items() if key != "allOf"}
    for part in parts:
        resolved = validate_json_object(part)
        while isinstance(reference := resolved.get("$ref"), str):
            resolved = _definition(reference, definitions)
        nested = resolved.get("allOf")
        if isinstance(nested, list):
            resolved = _merged(resolved, nested, definitions)
        for key, value in resolved.items():
            present = merged.get(key)
            if isinstance(present, dict) and isinstance(value, dict) and key == "properties":
                merged[key] = {**present, **value}
            elif isinstance(present, list) and isinstance(value, list) and key == "required":
                merged[key] = [*present, *value]
            elif key not in merged:
                merged[key] = value
            elif present != value and key not in _ANNOTATIONS:
                raise ClientGenerationError(f"conflicting allOf schemas: both set {key}")
    return merged


def _identity(
    schema: dict[str, JsonValue], definitions: dict[str, dict[str, JsonValue]], name: TypeName
) -> str:
    """The same text for objects with one name, one definition and one of all they refer to."""
    reached: dict[str, JsonValue] = {}
    pending: list[JsonValue] = [schema]
    while pending:
        value = pending.pop()
        if isinstance(value, list):
            pending += value
        elif isinstance(value, dict):
            pending += [item for key, item in value.items() if key != "$defs"]
            reference = value.get("$ref")
            if isinstance(reference, str) and reference not in reached:
                reached[reference] = _definition(reference, definitions)
                pending.append(reached[reference])
    declared = {key: item for key, item in schema.items() if key not in {"$defs", "default"}}
    return json.dumps([name.text, declared, reached], sort_keys=True)


__all__ = [
    "ANY",
    "NULL",
    "Choice",
    "ClientGenerationError",
    "ListOf",
    "MapOf",
    "Member",
    "Model",
    "Parameter",
    "Scalar",
    "ScalarKind",
    "SchemaReader",
    "SchemaType",
    "Signature",
    "TupleOf",
    "TypeName",
    "Union",
    "without_null",
]
