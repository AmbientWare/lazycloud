from __future__ import annotations

from collections.abc import Callable, Sequence
from dataclasses import dataclass
from pathlib import Path
from typing import TYPE_CHECKING

if TYPE_CHECKING:
    from lazycloud.client_export.contracts import ExportedApp, WrittenPackage
    from lazycloud.programs import AppFunctions
    from lazycloud.terminal import Terminal


@dataclass(frozen=True, slots=True)
class SdkRequirement:
    path: str
    unpinned: str
    pinned: str


@dataclass(frozen=True, slots=True)
class Language:
    label: str
    extension: str
    load: Callable[[Path, Terminal], tuple[AppFunctions, ...]]
    clients: Path
    write_clients: Callable[[Path, ExportedApp, Sequence[str]], WrittenPackage]
    sdk: SdkRequirement


def _load_python(file: Path, terminal: Terminal) -> tuple[AppFunctions, ...]:
    from lazycloud.programs.python import load_module

    return load_module(file)


def _write_python(output: Path, app: ExportedApp, apps: Sequence[str]) -> WrittenPackage:
    from lazycloud.client_export.python import write_package

    return write_package(output, app, apps)


def _load_go(file: Path, terminal: Terminal) -> tuple[AppFunctions, ...]:
    from lazycloud.programs.go import load_package

    return load_package(file.parent, terminal=terminal)


def _write_go(output: Path, app: ExportedApp, apps: Sequence[str]) -> WrittenPackage:
    from lazycloud.client_export.golang import write_package

    return write_package(output, app, apps)


LANGUAGES = {
    "python": Language(
        label="Python",
        extension=".py",
        load=_load_python,
        clients=Path("lazycloud_clients"),
        write_clients=_write_python,
        sdk=SdkRequirement("pyproject.toml", '"lazycloud-client"', '"lazycloud-client=={}"'),
    ),
    "go": Language(
        label="Go",
        extension=".go",
        load=_load_go,
        clients=Path("lazycloudclients"),
        write_clients=_write_go,
        sdk=SdkRequirement(
            "go.mod",
            "github.com/AmbientWare/lazycloud-go v0.0.0",
            "github.com/AmbientWare/lazycloud-go v{}",
        ),
    ),
}
DEFAULT_LANGUAGE = "python"

__all__ = ["DEFAULT_LANGUAGE", "LANGUAGES", "Language", "SdkRequirement"]
