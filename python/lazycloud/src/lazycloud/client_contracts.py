from __future__ import annotations

import inspect
from collections.abc import Callable, Mapping
from typing import Any, cast, get_origin, get_type_hints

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
from lazycloud._shared.replies import Reply
from lazycloud._shared.serialization import to_json_value
from lazycloud.abstractions.metadata import SchemaInput, schema_metadata
from lazycloud.contracts.api import ClientContract, ClientParameter, ParameterKind
from lazycloud.exceptions import ProgramError
from lazycloud.json_contracts import validate_json_object


def build_client_contract(
    func: Callable[..., Any],
    *,
    kind: DeploymentKind,
    inputs: SchemaInput = None,
    outputs: SchemaInput = None,
) -> ClientContract:
    hints = _type_hints(func)
    signature = inspect.signature(func)
    described = _described_inputs(inputs, signature)
    parameters = [
        _parameter(
            name,
            parameter,
            described[name]
            if name in described
            else _annotation_schema(
                hints.get(name, Any), place=f"parameter {name} of {_name(func)}"
            ),
        )
        for name, parameter in signature.parameters.items()
        if name not in {"self", "cls"}
    ]
    return_schema = _return_schema(
        func,
        hints=hints,
        outputs=outputs,
        contract=_ResponseSchema if kind is DeploymentKind.endpoint else _ResultSchema,
    )
    return ClientContract(parameters=parameters, return_schema=return_schema)


def _type_hints(func: Callable[..., Any]) -> dict[str, Any]:
    try:
        return get_type_hints(func, include_extras=True)
    except Exception as exc:
        annotations = getattr(func, "__annotations__", {})
        if not annotations:
            return {}
        raise ProgramError(
            f"could not resolve type annotations for {_name(func)}; "
            "client-exported callables must use importable annotations"
        ) from exc


def _name(func: Callable[..., Any]) -> str:
    return getattr(func, "__qualname__", getattr(func, "__name__", "callable"))


_PARAMETER_KINDS = {
    inspect.Parameter.POSITIONAL_OR_KEYWORD: ParameterKind.either,
    inspect.Parameter.POSITIONAL_ONLY: ParameterKind.positional,
    inspect.Parameter.KEYWORD_ONLY: ParameterKind.keyword,
    inspect.Parameter.VAR_POSITIONAL: ParameterKind.rest_positional,
    inspect.Parameter.VAR_KEYWORD: ParameterKind.rest_keyword,
}


def _parameter(
    name: str, parameter: inspect.Parameter, json_schema: dict[str, JsonValue]
) -> ClientParameter:
    kind = _PARAMETER_KINDS[parameter.kind]
    if parameter.default is inspect.Parameter.empty:
        return ClientParameter(name=name, json_schema=json_schema, required=True, kind=kind)
    return ClientParameter(
        name=name,
        json_schema=json_schema,
        required=False,
        default=_default_payload(parameter.default),
        kind=kind,
    )


def _described_inputs(
    inputs: SchemaInput, signature: inspect.Signature
) -> dict[str, dict[str, JsonValue]]:
    if inputs is None:
        return {}
    schema = schema_metadata(inputs)
    fields = schema.get("fields")
    if not isinstance(fields, dict):
        fields = schema
    unknown = [name for name in fields if name not in signature.parameters]
    if unknown:
        raise ProgramError(f"inputs describes {unknown[0]!r}, which is not a parameter")
    return {name: _json_schema_from_metadata(field) for name, field in fields.items()}


def _return_schema(
    func: Callable[..., Any],
    *,
    hints: Mapping[str, Any],
    outputs: SchemaInput,
    contract: type[_ValueSchema],
) -> dict[str, JsonValue]:
    if "return" in hints:
        return _annotation_schema(hints["return"], contract, place=f"the result of {_name(func)}")
    if outputs is not None:
        return _return_schema_from_explicit_schema(schema_metadata(outputs))
    signature = inspect.signature(func)
    if signature.return_annotation is not inspect.Signature.empty:
        return _annotation_schema(
            signature.return_annotation, contract, place=f"the result of {_name(func)}"
        )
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


class _ValueSchema(GenerateJsonSchema):
    """JSON Schema for values that travel as JSON, whose fields have one name both ways."""

    def bytes_schema(self, schema: core_schema.BytesSchema) -> dict[str, Any]:
        described = super().bytes_schema(schema)
        if described.get("format") == "binary":
            raise ProgramError(
                "bytes cannot be sent as JSON; put a file in a volume and pass its path"
            )
        return described

    def datetime_schema(self, schema: core_schema.DatetimeSchema) -> dict[str, Any]:
        if schema.get("tz_constraint") == "naive":
            return {"type": "string", "format": "date-time-local"}
        return super().datetime_schema(schema)

    def model_field_schema(self, schema: core_schema.ModelField) -> dict[str, Any]:
        sent = schema.get("serialization_alias")
        if sent != _accepted_name(schema.get("validation_alias")):
            raise ProgramError(
                f"a model field sent as {sent or 'its own name'!r} is read under another name; "
                "give it one alias for both"
            )
        return super().model_field_schema(schema)


class _ResultSchema(_ValueSchema):
    def model_fields_schema(self, schema: core_schema.ModelFieldsSchema) -> dict[str, Any]:
        return self._with_computed(super().model_fields_schema(schema), schema)

    def dataclass_args_schema(self, schema: core_schema.DataclassArgsSchema) -> dict[str, Any]:
        return self._with_computed(super().dataclass_args_schema(schema), schema)

    def json_schema(self, schema: core_schema.JsonSchema) -> dict[str, Any]:
        return super().json_schema(schema)["contentSchema"]

    def _with_computed(
        self,
        described: dict[str, Any],
        schema: core_schema.ModelFieldsSchema | core_schema.DataclassArgsSchema,
    ) -> dict[str, Any]:
        for field in schema.get("computed_fields", ()):
            name = field.get("alias", field["property_name"])
            described.setdefault("properties", {})[name] = self.computed_field_schema(field)
            described.setdefault("required", []).append(name)
        return described


class _ResponseSchema(_ResultSchema):
    """An endpoint may answer with bytes, which are its response body, or choose it in a Reply."""

    def dataclass_schema(self, schema: core_schema.DataclassSchema) -> dict[str, Any]:
        if schema["cls"] is Reply:
            args = cast("core_schema.DataclassArgsSchema", schema["schema"])
            body = next(field for field in args["fields"] if field["name"] == "body")
            return self.generate_inner(body["schema"])
        return super().dataclass_schema(schema)

    def bytes_schema(self, schema: core_schema.BytesSchema) -> dict[str, Any]:
        return GenerateJsonSchema.bytes_schema(self, schema)


def _accepted_name(alias: str | list[str | int] | list[list[str | int]] | None) -> str | None:
    if alias is None or isinstance(alias, str):
        return alias
    paths = [path if isinstance(path, list) else [path] for path in alias]
    return next((str(path[0]) for path in paths if len(path) == 1), None)


def _annotation_schema(
    annotation: Any, contract: type[_ValueSchema] = _ValueSchema, *, place: str
) -> dict[str, JsonValue]:
    if (
        annotation is inspect.Parameter.empty
        or annotation is inspect.Signature.empty
        or annotation is Any
    ):
        return {}
    if inspect.isroutine(annotation):
        raise ProgramError(
            f"{place}: invalid type annotation {annotation!r}; "
            "use a type, not a constructor or value"
        )
    try:
        schema = TypeAdapter(annotation).json_schema(
            ref_template="#/$defs/{model}", schema_generator=contract
        )
    except ProgramError as exc:
        raise ProgramError(f"{place}: {exc}") from None
    except (PydanticSchemaGenerationError, PydanticInvalidForJsonSchema) as exc:
        if not (
            isinstance(annotation, type)
            or get_origin(annotation) is not None
            or is_newtype(annotation)
            or is_typealiastype(annotation)
            or is_typevar(annotation)
            or getattr(annotation, "__module__", "") == "typing"
        ):
            raise ProgramError(f"{place}: invalid type annotation {annotation!r}") from exc
        raise ProgramError(
            f"{place}: {inspect.formatannotation(annotation)} cannot be sent as JSON; "
            "use JSON types, a dataclass or a Pydantic model, "
            "or pass a file in a volume or artifact"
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
    try:
        return to_json_value(value)
    except (TypeError, ValueError) as exc:
        raise ProgramError("default value is not JSON serializable") from exc


__all__ = ["build_client_contract"]
