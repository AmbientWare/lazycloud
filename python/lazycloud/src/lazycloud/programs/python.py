from __future__ import annotations

import contextlib
import importlib
import os
import shutil
import sys
import tomllib
import traceback
from pathlib import Path

from lazycloud._shared.env import importing_user_code
from lazycloud.abstractions.app import App
from lazycloud.exceptions import ProgramError, SdkError
from lazycloud.programs import AppFunctions
from lazycloud.references import module_name
from lazycloud.self_update import runs_as_a_tool

_ENTERED = "LAZYCLOUD_ENTERED_PROJECT"


def load_module(file: Path) -> tuple[AppFunctions, ...]:
    _enter_project(file.resolve())
    name = module_name(file)
    current_directory = str(Path.cwd())
    if current_directory not in sys.path:
        sys.path.insert(0, current_directory)
    with importing_user_code(), contextlib.redirect_stdout(sys.stderr):
        try:
            module = importlib.import_module(name)
        except Exception as exc:
            raise _located(exc) from exc
    if Path(module.__file__ or "").resolve() != file.resolve():
        raise ProgramError(
            f"{file} has the name of another Python module, {name}", hint="Rename the file."
        )
    apps = {id(value): value for value in vars(module).values() if isinstance(value, App)}
    if not apps:
        raise ProgramError(
            f"{file} defines no app",
            hint='Create one with lazycloud.App("name"), or import the one its workloads use.',
        )
    return tuple(app._functions() for app in apps.values())


def _located(error: Exception) -> ProgramError:
    message = f"{type(error).__name__}: {error}"
    if isinstance(error, SdkError):
        message = str(error)
    elif isinstance(error, SyntaxError):
        message = f"{type(error).__name__}: {error.msg}"
    lines = [
        (Path(frame.filename), frame.lineno)
        for frame in traceback.extract_tb(error.__traceback__)
        if frame.filename.endswith(".py")
    ]
    if isinstance(error, SyntaxError) and error.filename:
        lines.append((Path(error.filename), error.lineno))
    here = Path.cwd()
    own = [
        (path.relative_to(here), line)
        for path, line in lines
        if path.is_relative_to(here) and not {"site-packages", ".venv"} & set(path.parts)
    ]
    if own:
        path, line = own[-1]
        message = f"{path}:{line}: {message}"
    return ProgramError(message, hint=error.hint if isinstance(error, ProgramError) else "")


def _enter_project(file: Path) -> None:
    """Start over with the project's own CLI, whose environment has what `file` imports."""
    entered = os.environ.pop(_ENTERED, None)
    if not runs_as_a_tool():
        return
    command = _project_cli(file)
    if command is None:
        return
    if entered is not None:
        raise ProgramError(
            f"{file.name} is in the project {entered}, which does not have the LazyCloud SDK",
            hint="Add it there with `uv add lazycloud-client`.",
        )
    project, program = command
    sys.stdout.flush()
    sys.stderr.flush()
    os.execvpe(program[0], [*program, *sys.argv[1:]], {**os.environ, _ENTERED: str(project)})


def _project_cli(file: Path) -> tuple[Path, list[str]] | None:
    uv = shutil.which("uv")
    for directory in file.parents:
        cli = directory / ".venv" / "bin" / "lazycloud"
        is_project = _defines_project(directory / "pyproject.toml")
        locked = any((above / "uv.lock").is_file() for above in (directory, *directory.parents))
        if uv and is_project and (locked or not cli.is_file()):
            return directory, [uv, "run", "--project", str(directory), "lazycloud"]
        if cli.is_file():
            return directory, [str(cli)]
    return None


def _defines_project(pyproject: Path) -> bool:
    try:
        return "project" in tomllib.loads(pyproject.read_text())
    except FileNotFoundError:
        return False
    except tomllib.TOMLDecodeError as exc:
        raise ProgramError(f"{pyproject} is not valid TOML: {exc}") from exc


__all__ = ["load_module"]
