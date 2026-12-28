"""Writes an exported app as a typed Python package over `lazycloud.client_handles`."""

from __future__ import annotations

import json
import keyword
import re
from collections.abc import Iterable, Sequence
from dataclasses import dataclass, field
from pathlib import Path
from typing import assert_never

from pydantic import BaseModel

from lazycloud.client_export.contracts import (
    ExportedApp,
    Resource,
    ResourceKind,
    Route,
    WrittenPackage,
)
from lazycloud.client_export.schemas import (
    ANY,
    Choice,
    ClientGenerationError,
    ListOf,
    MapOf,
    Member,
    Model,
    Parameter,
    Scalar,
    ScalarKind,
    SchemaReader,
    SchemaType,
    TupleOf,
    Union,
)
from lazycloud.contracts.api import ParameterKind
from lazycloud.json_contracts import JsonValue

_HEADER = """\
from __future__ import annotations

from collections.abc import Iterator as _Iterator
from collections.abc import Sequence as _Sequence
from datetime import date as _date
from datetime import datetime as _datetime
from datetime import time as _time
from datetime import timedelta as _timedelta
from typing import Any as _Any
from typing import Literal as _Literal
from typing import overload as _overload
from urllib.parse import quote as _quote
from uuid import UUID as _UUID

from pydantic import BaseModel as _BaseModel
from pydantic import ConfigDict as _ConfigDict
from pydantic import Field as _Field
from pydantic import JsonValue as _JsonValue
from pydantic import TypeAdapter as _TypeAdapter
from lazycloud import Call as _Call
from lazycloud import DeployedEndpoint as _DeployedEndpoint
from lazycloud import DeployedFunction as _DeployedFunction
from lazycloud import DeployedWeb as _DeployedWeb
from lazycloud import Response as _Response
from lazycloud.abstractions.http_calls import (
    answer_value as _answer_value,
    is_json as _is_json,
    parameter_texts as _parameter_texts,
    successful as _successful,
)
from lazycloud.client_handles import FileContent as _FileContent
"""

_WEB_REQUEST = """\
    def request(
        self,
        *,
        method: str = 'POST',
        path: str = '',
        query: dict[str, _Any] | list[tuple[str, _Any]] | None = None,
        headers: dict[str, str] | None = None,
        body: bytes | str | None = None,
        json: _Any = None,
    ) -> _Response:
        return self._deployed.request(
            method=method, path=path, query=query, headers=headers, body=body, json=json
        )

    async def async_request(
        self,
        *,
        method: str = 'POST',
        path: str = '',
        query: dict[str, _Any] | list[tuple[str, _Any]] | None = None,
        headers: dict[str, str] | None = None,
        body: bytes | str | None = None,
        json: _Any = None,
    ) -> _Response:
        return await self._deployed.async_request(
            method=method, path=path, query=query, headers=headers, body=body, json=json
        )"""

# A generated name that hides one of these breaks the annotations after it.
_ANNOTATED = frozenset({"bool", "bytes", "dict", "float", "int", "list", "set", "str", "tuple"})
_FILE = Scalar(ScalarKind.binary)
_MODEL_ATTRIBUTES = frozenset(dir(BaseModel))
_FORMATS = {
    "date": "_date",
    "date-time": "_datetime",
    "date-time-local": "_datetime",
    "time": "_time",
    "duration": "_timedelta",
    "uuid": "_UUID",
}


def write_package(output: Path, app: ExportedApp, apps: Sequence[str]) -> WrittenPackage:
    if not output.name.isidentifier() or keyword.iskeyword(output.name):
        raise ClientGenerationError("output directory name must be a Python package identifier")
    source = _version_source(app)
    module = _module_name(app.name)
    package = output / module
    version = package / f"v_{app.version}"
    compile(source, str(version / "__init__.py"), "exec")
    _write_module(version, source)
    _write_module(
        package,
        f"from .v_{app.version} import *\nfrom .v_{app.version} import __all__ as __all__\n",
    )
    present = [
        name
        for name in map(_module_name, sorted(apps))
        if (output / name / "__init__.py").is_file()
    ]
    lines = ["from __future__ import annotations", ""]
    lines += [f"from . import {name} as {name}" for name in present]
    lines += ["", f"__all__ = {json.dumps(present, indent=4)}", ""]
    _write_module(output, "\n".join(lines))
    return WrittenPackage(f"{output.name}.{module}", package)


def _module_name(app: str) -> str:
    return f"{app}_" if keyword.iskeyword(app) else app


def _write_module(path: Path, source: str) -> None:
    path.mkdir(parents=True, exist_ok=True)
    (path / "__init__.py").write_text(source, encoding="utf-8")
    (path / "py.typed").write_text("", encoding="utf-8")


def _version_source(app: ExportedApp) -> str:
    symbols = _resource_symbols(app.resources)
    lines = [_HEADER, f"_WORKSPACE = {app.workspace!r}", ""]
    for symbol, resource in zip(symbols, app.resources, strict=True):
        lines += _resource_lines(resource, symbol=symbol)
    lines += ["", f"__all__ = {json.dumps(symbols, indent=4)}", ""]
    return "\n".join(lines)


def _resource_symbols(resources: Sequence[Resource]) -> list[str]:
    names = _Names()
    symbols: list[str] = []
    for resource in resources:
        base = _python_name(resource.manifest.name)
        if base in names.used:
            base = f"{base}_{resource.manifest.kind.value}"
        symbols.append(names.take(base, separator="_"))
    return symbols


@dataclass(slots=True)
class _Names:
    used: set[str] = field(default_factory=set)

    def take(self, base: str, *, separator: str = "") -> str:
        name, index = base, 2
        while name in self.used:
            name = f"{base}{separator}{index}"
            index += 1
        self.used.add(name)
        return name


@dataclass(slots=True)
class _Types:
    prefix: str
    models: dict[Model, str]
    aliases: list[tuple[str, str]]

    @staticmethod
    def of(reader: SchemaReader, prefix: str) -> _Types:
        private, public = _Names(), _Names()
        models: dict[Model, str] = {}
        aliases: list[tuple[str, str]] = []
        for model in reader.models:
            name = _python_class_name(model.name.text)
            models[model] = private.take(f"_{prefix}{name}")
            aliases.append((public.take(name), models[model]))
        return _Types(prefix, models, aliases)

    def annotation(self, schema: SchemaType) -> str:
        match schema:
            case Model():
                return self.models[schema]
            case Choice(values=values):
                return f"_Literal[{', '.join(repr(value) for value in values)}]"
            case Union(options=options):
                return " | ".join(dict.fromkeys(self.annotation(option) for option in options))
            case ListOf(item=item, unique=unique):
                return f"{'set' if unique else 'list'}[{self.annotation(item)}]"
            case TupleOf(items=items):
                return f"tuple[{', '.join(self.annotation(item) for item in items)}]"
            case MapOf(value=value):
                return f"dict[str, {self.annotation(value)}]"
            case Scalar(kind=kind, format=format_name):
                match kind:
                    case ScalarKind.any:
                        return "_JsonValue"
                    case ScalarKind.null:
                        return "None"
                    case ScalarKind.text:
                        return _FORMATS.get(format_name, "str")
                    case ScalarKind.binary:
                        return "_FileContent"
                    case ScalarKind.integer:
                        return "int"
                    case ScalarKind.number:
                        return "float"
                    case ScalarKind.boolean:
                        return "bool"
                    case _:
                        assert_never(kind)
            case _:
                assert_never(schema)

    def class_lines(self) -> list[str]:
        lines: list[str] = []
        for model, name in self.models.items():
            extra = "forbid" if model.closed else "allow"
            lines += [
                f"class {name}(_BaseModel):",
                f"    model_config = _ConfigDict(extra={extra!r})",
            ]
            names = _Names()
            for member in model.members:
                attribute = _python_name(member.name)
                if attribute in _MODEL_ATTRIBUTES:
                    attribute += "_"
                lines.append(f"    {self._field(member, names.take(attribute, separator='_'))}")
            lines.append("")
        lines += [f"{name}.model_rebuild()" for name in self.models.values()]
        return [*lines, ""] if lines else []

    def _field(self, member: Member, name: str) -> str:
        annotation = self.annotation(member.type)
        settings: list[str] = []
        if member.has_default:
            settings.append(f"default={member.default!r}")
            if not _is_plain(member.type, member.default):
                settings.append("validate_default=True")
        elif not member.required:
            settings.append("default=None")
            if "None" not in annotation:
                annotation += " | None"
                settings.append("exclude_if=lambda value: value is None")
        if name != member.name:
            settings.append(f"alias={member.name!r}")
        return f"{name}: {annotation}" + (f" = _Field({', '.join(settings)})" if settings else "")


def _is_plain(schema: SchemaType, default: JsonValue) -> bool:
    if default is None or isinstance(default, bool | int | float):
        return True
    options = schema.options if isinstance(schema, Union) else (schema,)
    if isinstance(default, str):
        return not any(isinstance(item, Scalar) and item.format in _FORMATS for item in options)
    if isinstance(default, list):
        items = [item.item for item in options if isinstance(item, ListOf) and not item.unique]
        return ANY in options or any(all(_is_plain(i, value) for value in default) for i in items)
    values = [item.value for item in options if isinstance(item, MapOf)]
    return ANY in options or any(all(_is_plain(v, i) for i in default.values()) for v in values)


@dataclass(frozen=True, slots=True)
class _Argument:
    wire_name: str
    name: str
    kind: ParameterKind
    annotation: str
    default: str | None


def _arguments(parameters: Iterable[Parameter], types: _Types) -> list[_Argument]:
    names = _Names({"self"})
    arguments: list[_Argument] = []
    defaulted = by_name = False
    for parameter in parameters:
        member, kind = parameter.member, parameter.kind
        annotation = types.annotation(member.type)
        default: str | None = None
        if not member.required and kind not in {
            ParameterKind.rest_positional,
            ParameterKind.rest_keyword,
        }:
            default = repr(member.default)
            if not _is_plain(member.type, member.default):
                default = f"_TypeAdapter({annotation}).validate_python({default})"
        # Python has no required argument after an optional one, except by name.
        by_name = by_name or (defaulted and default is None)
        if kind is ParameterKind.either and by_name:
            kind = ParameterKind.keyword
        defaulted = defaulted or default is not None
        name = names.take(_python_name(member.name), separator="_")
        arguments.append(_Argument(member.name, name, kind, annotation, default))
    return arguments


def _signature(arguments: Sequence[_Argument], *, accepts_calls: bool = False) -> str:
    parts = ["self"]
    kinds = {argument.kind for argument in arguments}
    if ParameterKind.rest_keyword in kinds and ParameterKind.positional not in kinds:
        parts.append("/")
    keyword_only = False
    for index, argument in enumerate(arguments):
        annotation = argument.annotation
        if accepts_calls:
            annotation = f"{annotation} | _Call[{annotation}]"
        declared = f"{argument.name}: {annotation}"
        if argument.default is not None:
            declared += f" = {argument.default}"
        match argument.kind:
            case ParameterKind.rest_positional:
                declared = f"*{declared}"
                keyword_only = True
            case ParameterKind.rest_keyword:
                declared = f"**{declared}"
            case ParameterKind.keyword if not keyword_only:
                parts.append("*")
                keyword_only = True
            case _:
                pass
        parts.append(declared)
        following = arguments[index + 1].kind if index + 1 < len(arguments) else None
        if argument.kind is ParameterKind.positional and following is not ParameterKind.positional:
            parts.append("/")
    return ", ".join(parts)


def _forwarded(arguments: Iterable[_Argument]) -> str:
    positional: list[str] = []
    keywords: list[str] = []
    for argument in arguments:
        match argument.kind:
            case ParameterKind.positional | ParameterKind.either:
                positional.append(argument.name)
            case ParameterKind.rest_positional:
                positional.append(f"*{argument.name}")
            case ParameterKind.rest_keyword:
                keywords.append(f"**{argument.name}")
            case ParameterKind.keyword:
                keywords.append(f"{argument.wire_name!r}: {argument.name}")
            case _:
                assert_never(argument.kind)
    if keywords:
        positional.append(f"**{{{', '.join(keywords)}}}")
    return ", ".join(positional)


def _resource_lines(resource: Resource, *, symbol: str) -> list[str]:
    manifest = resource.manifest
    reader = SchemaReader()
    call = reader.signature(manifest.client_contract) if manifest.client_contract else None
    types = _Types.of(reader, _python_class_name(symbol))
    body = [f"    {public} = {private}" for public, private in types.aliases]
    classes = types.class_lines()
    returns = types.annotation(call.returns) if call and call.returns else "_JsonValue"
    if manifest.kind is ResourceKind.endpoint and call and call.returns == _FILE:
        returns = "bytes"
    settings: dict[str, str] = {}
    if manifest.timeout_seconds is not None:
        settings["timeout"] = str(manifest.timeout_seconds)
    operations: list[str]
    match manifest.kind:
        case ResourceKind.function:
            deployed, typed = "_DeployedFunction", f"_DeployedFunction[{returns}]"
            settings = {"returns": returns}
            arguments = _arguments(call.parameters if call else (), types)
            operations = _function_lines(arguments, returns)
        case ResourceKind.endpoint:
            deployed, typed = "_DeployedEndpoint", f"_DeployedEndpoint[{returns}]"
            settings["methods"] = repr(manifest.methods)
            arguments = _arguments(call.parameters if call else (), types)
            settings["returns"] = returns
            operations = _endpoint_lines(arguments, returns)
        case ResourceKind.web:
            arguments = []
            deployed = typed = "_DeployedWeb"
            operations = [_WEB_REQUEST]
        case _:
            assert_never(manifest.kind)
    sent = [*classes, *(argument.annotation for argument in arguments)]
    if arguments and not any("_FileContent" in text for text in sent):
        settings["_takes_files"] = "False"
    taken = {"request", "async_request"}
    for route in resource.routes or ():
        name = _python_name(route.name)
        if name in taken or f"async_{name}" in taken:
            raise ClientGenerationError(f"duplicate OpenAPI operation name: {name}")
        taken |= {name, f"async_{name}"}
        route_classes, aliases, method = _route_lines(route, symbol=symbol, name=name)
        classes += route_classes
        operations += [*aliases, *method]
    class_name = f"_{_python_class_name(symbol)}{_python_class_name(manifest.kind.value)}"
    return [
        *classes,
        f"class {class_name}:",
        '    __slots__ = ("_deployed",)',
        *body,
        "",
        "    def __init__(self) -> None:",
        f"        self._deployed: {typed} = {deployed}(",
        f"            {manifest.app!r},",
        f"            {manifest.name!r},",
        *[f"            {name}={value}," for name, value in settings.items()],
        "            workspace=_WORKSPACE,",
        "        )",
        "",
        *operations,
        "",
        f"{symbol} = {class_name}()",
        "",
    ]


def _function_lines(arguments: list[_Argument], returns: str) -> list[str]:
    forwarded = _forwarded(arguments)
    lines: list[str] = []
    for name, result in (("remote", returns), ("spawn", f"_Call[{returns}]")):
        signature = _signature(arguments, accepts_calls=name == "spawn")
        lines += [
            f"    def {name}({signature}) -> {result}:",
            f"        return self._deployed.{name}({forwarded})",
            "",
            f"    async def async_{name}({signature}) -> {result}:",
            f"        return await self._deployed.async_{name}({forwarded})",
            "",
        ]
    inputs = "self, inputs: _Sequence[_Any]"
    return [
        *lines,
        f"    def spawn_map({inputs}) -> list[_Call[{returns}]]:",
        "        return self._deployed.spawn_map(inputs)",
        "",
        "    @_overload",
        f"    def map({inputs}, *, return_exceptions: _Literal[False] = False)"
        f" -> _Iterator[{returns}]: ...",
        "    @_overload",
        f"    def map({inputs}, *, return_exceptions: bool)"
        f" -> _Iterator[{returns} | Exception]: ...",
        f"    def map({inputs}, *, return_exceptions: bool = False) -> _Iterator[_Any]:",
        "        return self._deployed.map(inputs, return_exceptions=return_exceptions)",
        "",
    ]


def _endpoint_lines(arguments: list[_Argument], returns: str) -> list[str]:
    signature, forwarded = _signature(arguments), _forwarded(arguments)
    lines: list[str] = []
    for name, result in (("call", returns), ("request", "_Response")):
        lines += [
            f"    def {name}({signature}) -> {result}:",
            f"        return self._deployed.{name}({forwarded})",
            "",
            f"    async def async_{name}({signature}) -> {result}:",
            f"        return await self._deployed.async_{name}({forwarded})",
            "",
        ]
    return lines


def _route_lines(route: Route, *, symbol: str, name: str) -> tuple[list[str], list[str], list[str]]:
    reader = SchemaReader()
    call = reader.signature(route.contract)
    types = _Types.of(reader, _python_class_name(f"{symbol}_{name}"))
    aliases = [f"    {name}_{public} = {private}" for public, private in types.aliases]
    arguments = _arguments(call.parameters, types)
    placed: dict[str, list[_Argument]] = {}
    for argument in arguments:
        placed.setdefault(route.locations[argument.wire_name], []).append(argument)
    path = repr(route.path)
    for argument in placed.get("path", ()):
        marker = "{" + argument.wire_name + "}"
        text = f"','.join(_parameter_texts({argument.name}))"
        path += f".replace({marker!r}, _quote({text}, safe=''))"
    sent = [f"method={route.method!r}", f"path={path}"]
    if "query" in placed:
        entries = ", ".join(f"({item.wire_name!r}, {item.name})" for item in placed["query"])
        sent.append(f"query=[{entries}]")
    if "header" in placed:
        entries = ", ".join(f"{item.wire_name!r}: {item.name}" for item in placed["header"])
        sent.append(f"headers={{{entries}}}")
    for argument in placed.get("body", ()):
        sent.append(
            f"json=_TypeAdapter({argument.annotation})"
            f".dump_python({argument.name}, mode='json', by_alias=True, exclude_unset=True)"
        )
    method = _request_lines(
        name,
        _signature(arguments),
        ", ".join(sent),
        call.returns,
        types,
        raw_response=route.raw_response,
    )
    return types.class_lines(), aliases, ["", *method]


def _request_lines(
    name: str,
    signature: str,
    arguments: str,
    returns: SchemaType | None,
    types: _Types,
    *,
    raw_response: bool = False,
) -> list[str]:
    body_is_file = returns == _FILE
    annotation = "_Response"
    if returns is not None:
        annotation = "bytes" if body_is_file else types.annotation(returns)
    result = f"{annotation} | _Response" if returns and raw_response else annotation
    lines: list[str] = []
    for prefix, awaited, defined in (("", "", "def"), ("async_", "await ", "async def")):
        call = f"{awaited}self._deployed.{prefix}request({arguments})"
        lines.append(f"    {defined} {prefix}{name}({signature}) -> {result}:")
        if returns is None:
            lines += [f"        return {call}", ""]
            continue
        lines.append(f"        response = _successful({call})")
        if body_is_file:
            lines += ["        return response.body", ""]
            continue
        if raw_response:
            lines += [
                "        if response.body and not _is_json(response):",
                "            return response",
            ]
        value = "response.json() if response.body else None"
        if _may_be_text(returns):
            value = "_answer_value(response)"
        lines += [f"        return _TypeAdapter({annotation}).validate_python({value})", ""]
    return lines


def _may_be_text(answer: SchemaType) -> bool:
    match answer:
        case Union(options=options):
            return any(_may_be_text(option) for option in options)
        case Choice(values=values):
            return any(isinstance(value, str) for value in values)
        case Scalar(kind=kind):
            return kind in {ScalarKind.text, ScalarKind.any}
        case _:
            return False


def _python_class_name(value: str) -> str:
    words = re.split(r"[^0-9A-Za-z]+|_", value)
    name = "".join(word[:1].upper() + word[1:] for word in words if word)
    if not name or name[0].isdigit():
        name = f"Resource{name}"
    return name


def _python_name(value: str) -> str:
    name = re.sub(r"\W+", "_", value.strip()).strip("_").lower()
    if not name or name[0].isdigit() or keyword.iskeyword(name) or name in _ANNOTATED:
        name = f"resource_{name or 'handle'}"
    return name


__all__ = ["write_package"]
