"""Prints the public names of the Python SDK in the form names.json has them."""

from __future__ import annotations

import ast
import enum
import inspect
import json
import re
import sys
import textwrap
import types
import typing
from collections.abc import Callable, Iterator
from functools import cache
from typing import Any

from pydantic import BaseModel

import lazycloud

Names = dict[str, Any]
FUNCTIONS = (types.FunctionType, staticmethod, classmethod)


def snake(name: str) -> str:
    return re.sub(r"(?<=[a-z0-9])(?=[A-Z])|(?<=[A-Z])(?=[A-Z][a-z])", "_", name).lower()


def own(value: object) -> bool:
    return getattr(value, "__module__", "").partition(".")[0] == "lazycloud"


def arguments(function: Callable[..., Any]) -> list[str]:
    """The arguments in order; those after "*" are given by name."""
    kinds = inspect.Parameter
    parameters = [
        parameter
        for name, parameter in inspect.signature(function).parameters.items()
        if not name.startswith("_") and name not in {"self", "cls"}
    ]
    variable = {kinds.VAR_POSITIONAL, kinds.VAR_KEYWORD}
    if variable <= {parameter.kind for parameter in parameters}:
        parameters = [parameter for parameter in parameters if parameter.kind not in variable]
        rest = ["input"]
    else:
        rest = []
    positional: list[str] = []
    named: list[str] = []
    for parameter in parameters:
        optional = "?" if parameter.default is not kinds.empty else ""
        match parameter.kind:
            case kinds.KEYWORD_ONLY:
                named.append(parameter.name + optional)
            case kinds.VAR_POSITIONAL:
                positional.append(f"*{parameter.name}")
            case kinds.VAR_KEYWORD:
                named.append(f"**{parameter.name}")
            case _:
                positional.append(parameter.name + optional)
    return [*positional, *rest, *(["*", *named] if named else [])]


def bases(cls: type[Any]) -> list[type[Any]]:
    return [base for base in cls.__mro__ if own(base)]


def assigned(cls: type[Any]) -> Iterator[str]:
    for base in bases(cls):
        made = vars(base).get("__init__")
        if not isinstance(made, types.FunctionType) or made.__code__.co_filename == "<string>":
            continue
        for node in ast.walk(ast.parse(textwrap.dedent(inspect.getsource(made)))):
            if (
                isinstance(node, ast.Attribute)
                and isinstance(node.ctx, ast.Store)
                and isinstance(node.value, ast.Name)
                and node.value.id == "self"
            ):
                yield node.attr


def members(cls: type[Any]) -> Names:
    """Every public member by name: a function for a method, or else None."""
    found: Names = dict.fromkeys(assigned(cls))
    for base in reversed(bases(cls)):
        found |= dict.fromkeys(vars(base).get("__annotations__", {}))
        for name, value in vars(base).items():
            method = isinstance(value, FUNCTIONS)
            found[name] = inspect.unwrap(getattr(cls, name)) if method else None
    return {
        name: value
        for name, value in found.items()
        if not name.startswith("_") and name != "model_config"
    }


def described(cls: type[Any]) -> Names:
    found = members(cls)
    new: list[str] = []
    if issubclass(cls, BaseModel):
        given = cls.model_fields.items()
        new = ["*", *(name if field.is_required() else f"{name}?" for name, field in given)]
    elif any("__init__" in vars(base) for base in bases(cls)):
        new = arguments(cls)
    return {
        "new": new,
        "fields": [name for name, value in found.items() if value is None],
        "methods": {name: arguments(value) for name, value in found.items() if value},
    }


@cache
def scope(module: str) -> Names:
    """The names of a module, with those it imports only for type checking."""
    found = dict(vars(sys.modules[module]))
    for node in ast.parse(inspect.getsource(sys.modules[module])).body:
        if not (isinstance(node, ast.If) and "TYPE_CHECKING" in ast.unparse(node.test)):
            continue
        for line in node.body:
            if isinstance(line, ast.Import | ast.ImportFrom):
                exec(ast.unparse(line), found)
    return found


def types_in(annotation: Any, names: Names) -> Iterator[type[Any]]:
    if isinstance(annotation, str):
        annotation = eval(annotation, names)
    if isinstance(annotation, typing.TypeAliasType):
        annotation = annotation.__value__
    kind: Any = typing.get_origin(annotation) or annotation
    if isinstance(kind, type) and own(kind):
        yield kind
    if kind is not typing.Literal:
        # The parameters of a Callable are a list.
        if isinstance(annotation, list):
            annotation = tuple[*annotation]
        for part in typing.get_args(annotation):
            yield from types_in(part, names)


def returned(cls: type[Any]) -> Iterator[tuple[str, Callable[..., Any]]]:
    for base in bases(cls):
        for name, value in dict(vars(base)).items():
            for inside in ("fget", "func", "__func__"):
                value = getattr(value, inside, value)
            if isinstance(value, types.FunctionType) and not name.startswith("_"):
                yield name, value


def unexported(exported: Names) -> Iterator[str]:
    public = {id(value) for value in exported.values()}
    givers: dict[str, list[str]] = {}
    for name, value in exported.items():
        if isinstance(value, type) and own(value):
            functions = [(f"{name}.{member}", function) for member, function in returned(value)]
        else:
            functions = [(name, value)] if isinstance(value, types.FunctionType) else []
        for where, function in functions:
            annotation = function.__annotations__.get("return")
            for kind in types_in(annotation, scope(function.__module__)):
                if id(kind) not in public:
                    givers.setdefault(f"{kind.__module__}.{kind.__name__}", []).append(where)
    for kind, where in givers.items():
        yield f"{', '.join(dict.fromkeys(where))} returns {kind}, which lazycloud does not export"


def outside_the_family(exported: Names) -> Iterator[str]:
    for name, value in exported.items():
        family = {base.__name__ for base in getattr(value, "__mro__", [])}
        if "Exception" in family and "SdkError" not in family:
            yield f"{name} is not an SdkError"


def unlike_their_twin(exported: Names) -> Iterator[str]:
    for name, value in exported.items():
        if not isinstance(value, type) or not name.startswith("Async"):
            continue
        twin = exported.get(name.removeprefix("Async"))
        if twin is None:
            yield f"{name} is named after no exported class"
            continue
        wanted, found = described(twin)["methods"], described(value)["methods"]
        for method in sorted(wanted.keys() | found.keys()):
            if found.get(method) not in (["input"], wanted.get(method)):
                has = found.get(method, "nothing")
                yield f"{name}.{method} has {has}, {twin.__name__} {wanted.get(method, 'nothing')}"


def main() -> None:
    exported = {name: getattr(lazycloud, name) for name in sorted(lazycloud.__all__)}
    first: dict[int, str] = {}
    for name, value in exported.items():
        if id(value) not in first or getattr(value, "__name__", "") == name:
            first[id(value)] = name
    sections = ("objects", "functions", "aliases", "enums", "errors")
    found: Names = {section: {} for section in sections}
    constants: list[str] = []
    for name, value in exported.items():
        key = snake(name)
        origin = typing.get_origin(value) or value
        if first.get(id(origin), name) != name:
            found["aliases"][key] = snake(first[id(origin)])
        elif origin is typing.Literal:
            found["enums"][key] = list(typing.get_args(value))
        elif isinstance(value, types.FunctionType):
            found["functions"][key] = arguments(value)
        elif not isinstance(value, type):
            if isinstance(value, int | float | str):
                constants.append(name.lower())
            else:
                found["objects"][key] = {}
        elif issubclass(value, enum.Enum):
            found["enums"][key] = [member.value for member in value]
        elif issubclass(value, BaseException):
            found["errors"][key] = sorted(members(value))
        else:
            found["objects"][key] = described(exported[name])
    problems = [*unexported(exported), *outside_the_family(exported), *unlike_their_twin(exported)]
    print(json.dumps({**found, "constants": constants, "problems": sorted(set(problems))}))


main()
