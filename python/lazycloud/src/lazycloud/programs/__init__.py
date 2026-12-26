"""The kinds of program an app can be written in, and what each one gives.

Everything after `load_program` works from the types here, whatever language
the program is in.
"""

from __future__ import annotations

from collections.abc import Collection, Iterable, Mapping, Sequence
from dataclasses import dataclass
from pathlib import Path
from typing import TYPE_CHECKING, Protocol

from lazycloud._shared.deployments import DeploymentKind
from lazycloud.exceptions import ProgramError

if TYPE_CHECKING:
    from lazycloud._shared.image_building.authoring import LinuxArchitecture
    from lazycloud.abstractions.database import DatabaseDeclaration
    from lazycloud.abstractions.image import Image, ImageBuildResult
    from lazycloud.contracts.api import ClientContract, WorkloadSpec
    from lazycloud.terminal import Terminal

PREVIEWED_KINDS = frozenset({DeploymentKind.Function, DeploymentKind.Endpoint, DeploymentKind.Web})


class BuiltProgram(Protocol):
    def build(self, architecture: LinuxArchitecture) -> Mapping[str, Path]:
        """Compile the program as it is now; the files go at these workspace paths."""
        ...

    def inputs(self) -> Collection[Path]:
        """What the program is built from: files, and directories for the files in them."""
        ...


@dataclass(frozen=True, slots=True)
class WorkloadSource:
    """What a workload's containers find in their workspace.

    `tree` puts the source root there, under `prefix`.
    """

    tree: bool = True
    prefix: tuple[str, ...] = ()
    program: BuiltProgram | None = None


class WorkloadDefinition(Protocol):
    _app_slug: str

    @property
    def image(self) -> Image: ...

    @property
    def machine(self) -> str | None: ...

    @property
    def kind(self) -> DeploymentKind: ...

    @property
    def resource_name(self) -> str: ...

    def client_contract(self) -> ClientContract | None: ...

    def source(self, root: Path) -> WorkloadSource: ...

    def declared_databases(self) -> Sequence[DatabaseDeclaration]: ...

    def workload_spec(self, *, source_sha256: str, image: ImageBuildResult) -> WorkloadSpec: ...


@dataclass(frozen=True, slots=True)
class AppFunctions:
    app: str
    functions: tuple[WorkloadDefinition, ...]
    prune: bool = False


@dataclass(frozen=True, slots=True)
class Selection:
    """What a reference names: complete apps, or one workload."""

    reference: str
    apps: tuple[AppFunctions, ...] = ()
    workload: WorkloadDefinition | None = None

    def definitions(self) -> tuple[AppFunctions, ...]:
        if self.workload is None:
            return self.apps
        return (AppFunctions(self.workload._app_slug, (self.workload,)),)

    def only(
        self, command: str, kinds: Collection[DeploymentKind] = tuple(DeploymentKind)
    ) -> WorkloadDefinition:
        accepted = ", ".join(kind.value for kind in DeploymentKind if kind in kinds)
        if self.workload is not None:
            if self.workload.kind in kinds:
                return self.workload
            raise ProgramError(
                f"{self.reference} is a {self.workload.kind.value}; "
                f"`lazycloud {command}` takes a workload of kind {accepted}"
            )
        candidates = [item for app in self.apps for item in app.functions if item.kind in kinds]
        if len(candidates) == 1:
            return candidates[0]
        if not candidates:
            raise ProgramError(
                f"{self.reference} defines no workload `lazycloud {command}` takes",
                hint=f"It takes a workload of kind {accepted}.",
            )
        raise ProgramError(
            f"{self.reference} defines several workloads; `lazycloud {command}` takes one",
            hint="Name one of: "
            + ", ".join(f"{item.kind.value} {item.resource_name}" for item in candidates),
        )


def load_program(reference: str, *, terminal: Terminal) -> Selection:
    """Load what a reference names.

    A reference is a Python module or file, or a directory that holds a Go
    main package; `:name` after it selects one part.
    """
    location, separator, name = reference.partition(":")
    if not location or (separator and not name):
        raise ProgramError(
            f"{reference!r} is not a reference",
            hint="Use module:name, path/file.py:name, or a Go package's directory such as .:name.",
        )
    directory = Path(location).expanduser()
    is_python = (directory / "__init__.py").is_file()
    if directory.is_dir() and not is_python and any(directory.glob("*.go")):
        from lazycloud.programs.go import load_package

        return load_package(directory, name, reference=reference, terminal=terminal)
    from lazycloud.programs.python import load_module

    return load_module(location, name, reference=reference)


def deployed_apps(defined: Iterable[AppFunctions], *, prune: bool = False) -> list[AppFunctions]:
    """What a deploy of these definitions makes current, one entry for each app name.

    Sandboxes are never deployed; each start of one prepares its own release. An
    app of nothing else is left out while another has something to deploy.
    """
    combined: dict[str, dict[tuple[DeploymentKind, str], WorkloadDefinition]] = {}
    for app in defined:
        workloads = combined.setdefault(app.app, {})
        for workload in app.functions:
            if workload.kind is DeploymentKind.Sandbox:
                continue
            key = (workload.kind, workload.resource_name)
            if workloads.setdefault(key, workload) is not workload:
                raise ProgramError(f"app {app.app} defines {key[0].value} {key[1]} twice")
    apps = [
        AppFunctions(name, tuple(workloads.values()), prune=prune)
        for name, workloads in combined.items()
    ]
    return [app for app in apps if app.functions or prune] or apps


__all__ = [
    "PREVIEWED_KINDS",
    "AppFunctions",
    "BuiltProgram",
    "Selection",
    "WorkloadDefinition",
    "WorkloadSource",
    "deployed_apps",
    "load_program",
]
