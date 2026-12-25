from __future__ import annotations

import dataclasses
import inspect
from collections.abc import Callable, Mapping
from typing import Any, get_origin, get_type_hints

from pydantic import (
    JsonValue,
    PydanticInvalidForJsonSchema,
    PydanticSchemaGenerationError,
    TypeAdapter,
)
from pydantic.json_schema import GenerateJsonSchema
from pydantic_core import core_schema
from typing_inspection.typing_objects import is_newtype, is_typealiastype, is_typevar

from lazycloud._shared.deployments import DeploymentKind
from lazycloud._shared.serialization import to_json_value
from lazycloud.abstractions.metadata import SchemaInput, schema_metadata
from lazycloud.contracts.api import ClientContract, ClientParameter, ParameterKind
from lazycloud.json_contracts import validate_json_object

_MISSING = object()


class ClientContractError(ValueError):
    pass


def build_client_contract(
    func: Callable[..., Any],
    *,
    kind: DeploymentKind,
    inputs: SchemaInput = None,
    outputs: SchemaInput = None,
) -> ClientContract | None:
    if kind not in {DeploymentKind.Function, DeploymentKind.Endpoint, DeploymentKind.Web}:
        return None

    hints = _type_hints(func)
    signature = inspect.signature(func)
    parameters = (
        _parameters_from_schema(schema_metadata(inputs))
        if inputs is not None
        else [
            _parameter_from_signature(name, parameter, hints)
            for name, parameter in signature.parameters.items()
            if name not in {"self", "cls"}
        ]
    )
    return_schema = _return_schema(
        func,
        hints=hints,
        outputs=outputs,
        contract=_ResponseSchema if kind is DeploymentKind.Endpoint else _ValueSchema,
    )
    return ClientContract(parameters=parameters, return_schema=return_schema)


def web_client_contract() -> ClientContract:
    return ClientContract(
        parameters=[
            _client_parameter(
                "method",
                {"type": "string"},
                required=False,
                default="POST",
                kind=ParameterKind.keyword,
            ),
            _client_parameter(
                "path",
                {"type": "string"},
                required=False,
                default="",
                kind=ParameterKind.keyword,
            ),
            _client_parameter(
                "json",
                {"anyOf": [{}, {"type": "null"}]},
                required=False,
                kind=ParameterKind.keyword,
            ),
            _client_parameter(
                "data",
                {
                    "anyOf": [
                        {"type": "string", "format": "binary"},
                        {"type": "string"},
                        {"type": "null"},
                    ]
                },
                required=False,
                kind=ParameterKind.keyword,
            ),
            _client_parameter(
                "headers",
                {
                    "anyOf": [
                        {
                            "type": "object",
                            "additionalProperties": {"type": "string"},
                        },
                        {"type": "null"},
                    ]
                },
                required=False,
                kind=ParameterKind.keyword,
            ),
            _client_parameter(
                "params",
                {
                    "anyOf": [
                        {"type": "object"},
                        {
                            "type": "array",
                            "items": {
                                "type": "array",
                                "prefixItems": [{"type": "string"}, {}],
                                "minItems": 2,
                                "maxItems": 2,
                            },
                        },
                        {"type": "null"},
                    ]
                },
                required=False,
                kind=ParameterKind.keyword,
            ),
        ],
        return_schema={},
    )


def _type_hints(func: Callable[..., Any]) -> dict[str, Any]:
    try:
        return get_type_hints(func, include_extras=True)
    except Exception as exc:
        annotations = getattr(func, "__annotations__", {})
        if not annotations:
            return {}
        name = getattr(func, "__qualname__", getattr(func, "__name__", "callable"))
        raise ClientContractError(
            f"could not resolve type annotations for {name}; "
            "client-exported callables must use importable annotations"
        ) from exc


_PARAMETER_KINDS = {
    inspect.Parameter.POSITIONAL_OR_KEYWORD: ParameterKind.either,
    inspect.Parameter.POSITIONAL_ONLY: ParameterKind.positional,
    inspect.Parameter.KEYWORD_ONLY: ParameterKind.keyword,
    inspect.Parameter.VAR_POSITIONAL: ParameterKind.rest_positional,
    inspect.Parameter.VAR_KEYWORD: ParameterKind.rest_keyword,
}


def _parameter_from_signature(
    name: str,
    parameter: inspect.Parameter,
    hints: Mapping[str, Any],
) -> ClientParameter:
    default = parameter.default
    return ClientParameter(
        name=name,
        json_schema=_annotation_schema(hints.get(name, Any)),
        required=default is inspect.Parameter.empty,
        default=_default_payload(default),
        kind=_PARAMETER_KINDS[parameter.kind],
    )


def _parameters_from_schema(schema: dict[str, JsonValue]) -> list[ClientParameter]:
    fields = schema.get("fields") if isinstance(schema, dict) else {}
    if not isinstance(fields, dict):
        fields = schema
    parameters: list[ClientParameter] = []
    for name, field in fields.items():
        if not isinstance(name, str):
            continue
        parameters.append(
            _client_parameter(
                name,
                _json_schema_from_metadata(field),
                required=True,
            )
        )
    return parameters


def _return_schema(
    func: Callable[..., Any],
    *,
    hints: Mapping[str, Any],
    outputs: SchemaInput,
    contract: type[_ValueSchema],
) -> dict[str, JsonValue]:
    if "return" in hints:
        return _annotation_schema(hints["return"], contract)
    if outputs is not None:
        return _return_schema_from_explicit_schema(schema_metadata(outputs))
    signature = inspect.signature(func)
    if signature.return_annotation is not inspect.Signature.empty:
        return _annotation_schema(signature.return_annotation, contract)
    return {}


def _return_schema_from_explicit_schema(
    schema: dict[str, JsonValue],
) -> dict[str, JsonValue]:
    fields = schema.get("fields") if isinstance(schema, dict) else {}
    if not isinstance(fields, dict):
        fields = schema
    if not fields:
        return {}
    return _json_schema_from_metadata({"type": "object", "fields": fields})


def _client_parameter(
    name: str,
    json_schema: dict[str, JsonValue],
    *,
    required: bool,
    default: JsonValue = None,
    kind: ParameterKind = ParameterKind.either,
) -> ClientParameter:
    return ClientParameter(
        name=name,
        json_schema=json_schema,
        required=required,
        default=default,
        kind=kind,
    )


class _ValueSchema(GenerateJsonSchema):
    """JSON Schema for values that travel as JSON, whose fields have one name both ways."""

    def bytes_schema(self, schema: core_schema.BytesSchema) -> dict[str, Any]:
        described = super().bytes_schema(schema)
        if described.get("format") == "binary":
            raise ClientContractError(
                "bytes cannot be sent as JSON; put a file in a volume and pass its path"
            )
        return described

    def model_field_schema(self, schema: core_schema.ModelField) -> dict[str, Any]:
        sent = schema.get("serialization_alias")
        if sent != _accepted_name(schema.get("validation_alias")):
            raise ClientContractError(
                f"a model field sent as {sent or 'its own name'!r} is read under another name; "
                "give it one alias for both"
            )
        return super().model_field_schema(schema)


class _ResponseSchema(_ValueSchema):
    """An endpoint may answer with bytes, which are its response body."""

    def bytes_schema(self, schema: core_schema.BytesSchema) -> dict[str, Any]:
        return GenerateJsonSchema.bytes_schema(self, schema)


def _accepted_name(alias: str | list[str | int] | list[list[str | int]] | None) -> str | None:
    if alias is None or isinstance(alias, str):
        return alias
    paths = [path if isinstance(path, list) else [path] for path in alias]
    return next((str(path[0]) for path in paths if len(path) == 1), None)


def _annotation_schema(
    annotation: Any, contract: type[_ValueSchema] = _ValueSchema
) -> dict[str, JsonValue]:
    if (
        annotation is inspect.Parameter.empty
        or annotation is inspect.Signature.empty
        or annotation is Any
    ):
        return {}
    if inspect.isroutine(annotation):
        raise ClientContractError(
            f"invalid type annotation {annotation!r}; use a type, not a constructor or value"
        )
    try:
        schema = TypeAdapter(annotation).json_schema(
            ref_template="#/$defs/{model}", schema_generator=contract
        )
    except (PydanticSchemaGenerationError, PydanticInvalidForJsonSchema) as exc:
        if not (
            isinstance(annotation, type)
            or get_origin(annotation) is not None
            or is_newtype(annotation)
            or is_typealiastype(annotation)
            or is_typevar(annotation)
            or getattr(annotation, "__module__", "") == "typing"
        ):
            raise ClientContractError(f"invalid type annotation {annotation!r}") from exc
        raise ClientContractError(
            f"{inspect.formatannotation(annotation)} cannot be sent as JSON; use JSON types, "
            "a dataclass or a Pydantic model, or pass a file in a volume or artifact"
        ) from exc
    return validate_json_object(schema)


def _json_schema_from_metadata(value: JsonValue) -> dict[str, JsonValue]:
    if isinstance(value, str):
        field_type = value
        fields: dict[str, JsonValue] = {}
    elif isinstance(value, dict):
        field_type = str(value.get("type", ""))
        raw_fields = value.get("fields")
        fields = raw_fields if isinstance(raw_fields, dict) else {}
    else:
        return {}

    if fields:
        return {
            "type": "object",
            "properties": {
                str(name): _json_schema_from_metadata(field) for name, field in fields.items()
            },
            "required": [str(name) for name in fields],
        }
    if field_type in {"string", "integer", "number", "boolean", "object"}:
        return {"type": field_type}
    if field_type == "file":
        return {"type": "string", "format": "binary"}
    if field_type in {"array", "list"}:
        return {"type": "array", "items": {}}
    return {}


def _default_payload(value: object) -> JsonValue:
    if value is inspect.Parameter.empty or value is _MISSING or value is dataclasses.MISSING:
        return None
    try:
        return to_json_value(value)
    except (TypeError, ValueError) as exc:
        raise ClientContractError("default value is not JSON serializable") from exc


__all__ = [
    "ClientContractError",
    "build_client_contract",
    "web_client_contract",
]
