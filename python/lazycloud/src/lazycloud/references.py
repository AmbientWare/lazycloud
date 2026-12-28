from __future__ import annotations

import importlib.util
import inspect
import sys
from collections.abc import Callable, Iterable, Iterator
from dataclasses import dataclass
from pathlib import Path
from typing import Any

from lazycloud.exceptions import ProgramError
from lazycloud.programs import WorkloadSource, project_path


def import_folders() -> list[Path]:
    project = Path.cwd().resolve()
    entries = dict.fromkeys(Path(entry).resolve() for entry in sys.path)
    return [
        entry.relative_to(project)
        for entry in entries
        if project in entry.parents
        and entry.is_dir()
        and not entry.is_relative_to(Path(sys.prefix).resolve())
        and not (entry / "__init__.py").is_file()
    ]


def module_name(file: Path) -> str:
    relative = project_path(file)
    holding = [folder for folder in import_folders() if relative.is_relative_to(folder)]
    if holding:
        relative = relative.relative_to(max(holding, key=lambda folder: len(folder.parts)))
    parts = relative.parent.parts if file.name == "__init__.py" else relative.with_suffix("").parts
    if not parts or not all(part.isidentifier() for part in parts):
        raise ProgramError(
            f"Python cannot import {relative}",
            hint="Name its folders and the file with letters, digits and underscores only.",
        )
    return ".".join(parts)


_PACKAGE = Path(__file__).resolve().parent


def project_line(innermost_first: Iterable[tuple[str, int | None]]) -> str:
    here = Path.cwd()
    for file, line in innermost_first:
        path = Path(file)
        if (
            path.suffix == ".py"
            and path.is_relative_to(here)
            and not path.is_relative_to(_PACKAGE)
            and not {"site-packages", ".venv"} & set(path.parts)
        ):
            return f"{path.relative_to(here)}:{line}: "
    return ""


def calling_line() -> str:
    def callers() -> Iterator[tuple[str, int]]:
        frame = sys._getframe(1)
        while frame is not None:
            yield frame.f_code.co_filename, frame.f_lineno
            frame = frame.f_back

    return project_line(callers())


def refuse_unimportable(func: Callable[..., Any]) -> None:
    name = str(getattr(func, "__qualname__", ""))
    if "<" in name:
        shown = name.rpartition(".")[2]
        raise ProgramError(
            f"{'a lambda' if shown == '<lambda>' else shown} cannot be imported by a container",
            hint="Define it with `def` at the top level of its file.",
        )


def dotted_reference(func: Callable[..., Any]) -> str:
    module = getattr(func, "__module__", "") or ""
    name = getattr(func, "__qualname__", None) or getattr(func, "__name__", None)
    if name is None:
        # An ASGI application instance (FastAPI, Starlette, or a raw callable
        # object) carries no name of its own, and `__module__` resolves through
        # its class to the framework package. Naming that would produce a handler
        # that cannot import, so resolve the module the instance is bound in.
        return _bound_instance_reference(func)
    if module in {"", "__main__"}:
        module = _main_module(func, name)
    return f"{module}:{name}"


@dataclass(frozen=True, order=True, slots=True)
class _ModuleBinding:
    in_installed_package: bool
    module_name: str
    attribute: str


def _bound_instance_reference(target: object) -> str:
    bindings: list[_ModuleBinding] = []
    for module_name, module in list(sys.modules.items()):
        if module is None or module_name.startswith("_"):
            continue
        try:
            namespace = vars(module)
        except TypeError:
            continue
        for attribute, value in namespace.items():
            if value is target and not attribute.startswith("_"):
                bindings.append(
                    _ModuleBinding(_is_installed_module(module), module_name, attribute)
                )
    if not bindings:
        raise ProgramError(
            "cannot build a deployable handler reference for an application instance: "
            "it is not bound to a module attribute. Assign it at module level, or "
            "deploy the module attribute that holds it."
        )
    binding = _user_module_first_then_by_name(bindings)
    return f"{binding.module_name}:{binding.attribute}"


def _user_module_first_then_by_name(bindings: list[_ModuleBinding]) -> _ModuleBinding:
    return min(bindings)


def _is_installed_module(module: Any) -> bool:
    source = getattr(module, "__file__", None)
    if not isinstance(source, str):
        return True
    return "site-packages" in source or "dist-packages" in source


def module_source(reference: str, root: Path) -> WorkloadSource:
    module = reference.partition(":")[0]
    source = _handler_module_source(module, root)
    try:
        relative = source.relative_to(root)
    except ValueError as exc:
        msg = f"handler module {source} is outside deployment source root {root}"
        raise ProgramError(msg) from exc
    relative_parts = (
        relative.parent.parts if relative.name == "__init__.py" else relative.with_suffix("").parts
    )
    module_parts = tuple(module.split("."))
    if not all(part.isidentifier() for part in module_parts):
        raise ProgramError(f"handler module {module!r} is not importable")
    if any(relative_parts == (*folder.parts, *module_parts) for folder in import_folders()):
        return WorkloadSource()
    if relative_parts and module_parts[-len(relative_parts) :] != relative_parts:
        msg = (
            f"handler module {module!r} does not match its source path {relative}; "
            "load the handler through its canonical module name"
        )
        raise ProgramError(msg)
    return WorkloadSource(prefix=module_parts[: len(module_parts) - len(relative_parts)])


def _module_file(module: str) -> Path | None:
    loaded = getattr(sys.modules.get(module), "__file__", None)
    if isinstance(loaded, str) and loaded:
        return Path(loaded).resolve()
    try:
        spec = importlib.util.find_spec(module)
    except (ImportError, ValueError):
        return None
    if spec is None or not spec.has_location or spec.origin is None:
        return None
    return Path(spec.origin).resolve()


def _handler_module_source(module: str, root: Path) -> Path:
    if (file := _module_file(module)) is not None:
        return file
    relative = Path(*module.split("."))
    for candidate in (root / relative.with_suffix(".py"), root / relative / "__init__.py"):
        if candidate.is_file():
            return candidate.resolve()
    raise ProgramError(f"handler module {module!r} is not present in deployment source root {root}")


def _main_module(func: Callable[..., Any], name: str) -> str:
    source_file = getattr(inspect.getmodule(func), "__file__", None)
    if not source_file:
        raise ProgramError(
            f"cannot build a deployable handler reference for {name!r}: it is defined "
            "in __main__ without a source file; move it into an importable module"
        )
    return module_name(Path(source_file))
