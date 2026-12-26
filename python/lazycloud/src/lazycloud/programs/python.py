from __future__ import annotations

import importlib
import sys
from pathlib import Path
from types import ModuleType
from typing import cast

from lazycloud._shared.env import importing_user_code
from lazycloud.abstractions.app import App
from lazycloud.abstractions.endpoint import ASGI, Endpoint, HttpWorkload
from lazycloud.abstractions.function import Function
from lazycloud.abstractions.pod import Pod
from lazycloud.abstractions.sandbox import Sandbox
from lazycloud.exceptions import ProgramError
from lazycloud.programs import Selection, WorkloadDefinition

_MISSING = object()
_WORKLOADS = (Function, Endpoint, ASGI, Pod, Sandbox)


def load_module(location: str, name: str, *, reference: str) -> Selection:
    """Import the module at `location` and take its only app, or the object `name` names."""
    module = _import(location)
    if not name:
        return Selection(reference, apps=(_only_app(module, location).definition(),))
    target = _attribute(module, name, location)
    if isinstance(target, App):
        return Selection(reference, apps=(target.definition(),))
    if isinstance(target, HttpWorkload):
        # The object may not know the name it is bound to, as an ASGI
        # application's is its framework's.
        target.set_handler(f"{module.__name__}:{name}")
    if not isinstance(target, _WORKLOADS):
        raise ProgramError(
            f"{reference} is a {type(target).__name__}, not an app or a workload",
            hint=_defined_handlers_hint(location, module),
        )
    return Selection(reference, workload=cast("WorkloadDefinition", target))


def _attribute(module: ModuleType, path: str, location: str) -> object:
    target: object = module
    owner = module.__name__
    for part in path.split("."):
        found = getattr(target, part, _MISSING)
        if found is _MISSING:
            if target is module:
                raise ProgramError(
                    f"module {owner} has no attribute {part!r}",
                    hint=_defined_handlers_hint(location, module),
                )
            raise ProgramError(f"{owner} has no attribute {part!r}")
        target = found
        owner = f"{owner}.{part}"
    return target


def _only_app(module: ModuleType, location: str) -> App:
    apps: dict[int, tuple[str, App]] = {}
    for name, value in vars(module).items():
        if isinstance(value, App):
            apps.setdefault(id(value), (name, value))
    if not apps:
        raise ProgramError(f"no App found in {location}; use {location}:handler")
    if len(apps) > 1:
        choices = ", ".join(f"{location}:{name}" for name, _ in apps.values())
        raise ProgramError(f"multiple apps found; select one: {choices}")
    return next(iter(apps.values()))[1]


def _defined_handlers_hint(location: str, module: ModuleType) -> str:
    names = sorted(
        name for name, value in vars(module).items() if isinstance(value, (App, *_WORKLOADS))
    )
    if not names:
        return f"{location} defines no app or workload."
    return f"Apps and workloads in {location}: " + ", ".join(f"{location}:{name}" for name in names)


def _import(location: str) -> ModuleType:
    path = Path(location).expanduser()
    is_path = location.endswith(".py") or path.exists()
    module_name = _module_name_for_path(path, location) if is_path else location
    current_directory = str(Path.cwd())
    if current_directory not in sys.path:
        sys.path.insert(0, current_directory)
    try:
        with importing_user_code():
            module = importlib.import_module(module_name)
    except ModuleNotFoundError as exc:
        if exc.name and f"{module_name}.".startswith(f"{exc.name}."):
            raise ProgramError(f"there is no Python module {module_name}") from exc
        raise
    if getattr(module, "__file__", None) is None and path.is_dir():
        raise _holds_no_program(location)
    return module


def _holds_no_program(location: str) -> ProgramError:
    return ProgramError(
        f"{location} holds neither a Go main package nor a Python module",
        hint="Name a Go package's directory, such as . or ./cmd/billing, "
        "or a Python module, such as billing.app.",
    )


def _module_name_for_path(path: Path, location: str) -> str:
    resolved = path.resolve()
    if not resolved.exists():
        raise ProgramError(f"handler file not found: {path}")
    try:
        relative = resolved.relative_to(Path.cwd().resolve())
    except ValueError as exc:
        if resolved.is_dir():
            raise _holds_no_program(location) from exc
        raise ProgramError(
            f"handler file {resolved} is outside the current directory; run the command "
            "from the project root containing it so the deployed source bundle can load "
            "the handler"
        ) from exc
    parts = relative.with_suffix("").parts
    if not parts or not all(part.isidentifier() for part in parts):
        if resolved.is_dir():
            raise _holds_no_program(location)
        raise ProgramError(
            f"handler path {relative} is not importable as a Python module; "
            "every path segment must be a valid Python identifier"
        )
    return ".".join(parts)


__all__ = ["load_module"]
