"""The kinds of program an app can be written in, and what each one gives.

Everything after `load_program` works from the types here, whatever language
the program is in.
"""

from __future__ import annotations

import os
from collections import Counter
from collections.abc import Collection, Iterable, Mapping, Sequence
from dataclasses import dataclass
from pathlib import Path
from typing import TYPE_CHECKING, Protocol

from lazycloud._shared.deployments import DeploymentKind
from lazycloud.exceptions import ProgramError
from lazycloud.programs.languages import LANGUAGES

if TYPE_CHECKING:
    from lazycloud._shared.image_building.authoring import Architecture
    from lazycloud.abstractions.database import DatabaseDeclaration
    from lazycloud.abstractions.image import BuiltImage, Image
    from lazycloud.contracts.api import ClientContract, WorkloadSpec
    from lazycloud.terminal import Terminal

PREVIEWED_KINDS = frozenset({DeploymentKind.function, DeploymentKind.endpoint, DeploymentKind.web})


class BuiltProgram(Protocol):
    def build(self, architecture: Architecture) -> Mapping[str, Path]:
        """Compile the program as it is now; the files go at these workspace paths."""
        ...

    def inputs(self, architecture: Architecture) -> Collection[Path]: ...


@dataclass(frozen=True, slots=True)
class WorkloadSource:
    """What a workload's containers find in their workspace.

    `tree` puts the source root there, under `prefix`.
    """

    tree: bool = True
    prefix: tuple[str, ...] = ()
    program: BuiltProgram | None = None


class WorkloadDefinition(Protocol):
    @property
    def app(self) -> str: ...

    @property
    def workspace(self) -> str | None:
        """The one the app names, if any."""
        ...

    @property
    def image(self) -> Image: ...

    @property
    def machine(self) -> str | None: ...

    @property
    def kind(self) -> DeploymentKind: ...

    @property
    def resource_name(self) -> str: ...

    @property
    def label(self) -> str: ...

    @property
    def defined_at(self) -> str: ...

    def client_contract(self) -> ClientContract | None: ...

    def source(self, root: Path) -> WorkloadSource: ...

    def declared_databases(self) -> Sequence[DatabaseDeclaration]: ...

    def workload_spec(self, *, source_sha256: str, image: BuiltImage) -> WorkloadSpec: ...


def located(place: str, message: str) -> str:
    return f"{place}: {message}" if place else message


@dataclass(frozen=True, slots=True)
class AppFunctions:
    app: str
    functions: tuple[WorkloadDefinition, ...]
    prune: bool = False
    workspace: str | None = None


@dataclass(frozen=True, slots=True)
class Selection:
    """What a reference names: complete apps, or one workload."""

    reference: str
    apps: tuple[AppFunctions, ...] = ()
    workload: WorkloadDefinition | None = None

    def definitions(self) -> tuple[AppFunctions, ...]:
        if self.workload is None:
            return self.apps
        workload = self.workload
        return (AppFunctions(workload.app, (workload,), workspace=workload.workspace),)

    def only(
        self, command: str, kinds: Collection[DeploymentKind] = tuple(DeploymentKind)
    ) -> WorkloadDefinition:
        accepted = ", ".join(kind.value for kind in DeploymentKind if kind in kinds)
        if self.workload is not None:
            if self.workload.kind in kinds:
                return self.workload
            raise ProgramError(
                f"{self.reference} is of kind {self.workload.kind.value}; "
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
        file = self.reference.partition(":")[0]
        raise ProgramError(
            f"{self.reference} defines several workloads; `lazycloud {command}` takes one",
            hint=f"Name one of: {_choices(file, candidates, self.apps)}.",
        )


def load_program(reference: str, *, terminal: Terminal) -> Selection:
    """Load what a reference names.

    A reference is the file that defines the apps: `billing.app`, or its path with
    or without the extension. `:name` after it selects one app or workload by the name it
    was registered with. A name several share is spelled out, as `app.*` or
    `app.kind.name`.
    """
    location, separator, name = reference.partition(":")
    if not location.strip(".") or (separator and not name):
        raise ProgramError(f"{reference!r} is not a reference", hint=_REFERENCE_HINT)
    file = _program_file(location)
    project_path(file)
    apps = _BY_EXTENSION[file.suffix].load(file, terminal)
    return _select(apps, name, reference=reference, file=location)


def program_references(file: str, *, terminal: Terminal) -> list[str]:
    apps = load_program(file, terminal=terminal).apps
    workloads = [workload for app in apps for workload in app.functions]
    return _references(file, workloads, apps, of=apps)


def _program_file(location: str) -> Path:
    path = Path(location).expanduser()
    if path.suffix in _BY_EXTENSION:
        wanted = [path]
    else:
        if os.sep not in location:
            path = Path(*location.split("."))
        wanted = [path.parent / f"{path.name}{suffix}" for suffix in _BY_EXTENSION]
    found = [file for file in wanted if file.is_file()]
    if len(found) == 1:
        return found[0]
    if found:
        raise ProgramError(
            f"{location} names several files", hint=f"Name one of: {', '.join(map(str, found))}."
        )
    raise ProgramError(f"there is no file {' or '.join(map(str, wanted))}", hint=_REFERENCE_HINT)


def project_path(file: Path) -> Path:
    try:
        return file.resolve().relative_to(Path.cwd().resolve())
    except ValueError:
        raise ProgramError(
            f"{file} is outside the current directory, which holds the source a deploy uploads",
            hint="Run the command from the project's root.",
        ) from None


_BY_EXTENSION = {language.extension: language for language in LANGUAGES.values()}
_REFERENCE_HINT = (
    "Name the file that defines your app, such as app, or billing.app for one in a folder, "
    "and one app or workload in it as app:name."
)


def _select(apps: tuple[AppFunctions, ...], name: str, *, reference: str, file: str) -> Selection:
    if not name:
        return Selection(reference, apps=apps)
    workloads = [workload for app in apps for workload in app.functions]
    named_apps = tuple(app for app in apps if name in (app.app, f"{app.app}.*"))
    named = [item for item in workloads if name in (item.resource_name, _full_name(item))]
    if len(named_apps) + len(named) == 1:
        return Selection(reference, apps=named_apps, workload=named[0] if named else None)
    if named_apps or named:
        raise ProgramError(
            f"{reference} names several things",
            hint=f"Name one of: {_choices(file, named, apps, of=named_apps)}.",
        )
    raise ProgramError(
        f"{file} defines no app or workload named {name!r}",
        hint=f"It defines {_choices(file, workloads, apps, of=apps) or 'none'}.",
    )


def _choices(
    file: str,
    workloads: Iterable[WorkloadDefinition],
    apps: Sequence[AppFunctions],
    *,
    of: Iterable[AppFunctions] = (),
) -> str:
    return ", ".join(_references(file, workloads, apps, of=of))


def _references(
    file: str,
    workloads: Iterable[WorkloadDefinition],
    apps: Sequence[AppFunctions],
    *,
    of: Iterable[AppFunctions],
) -> list[str]:
    """References to the apps `of` and to `workloads`, spelled out where a short name is shared."""
    names = Counter(item.resource_name for app in apps for item in app.functions)
    names.update(app.app for app in apps)
    return [f"{file}:{app.app if names[app.app] == 1 else f'{app.app}.*'}" for app in of] + [
        f"{file}:{item.resource_name if names[item.resource_name] == 1 else _full_name(item)}"
        for item in workloads
    ]


def _full_name(workload: WorkloadDefinition) -> str:
    return f"{workload.app}.{workload.kind.value}.{workload.resource_name}"


def deployed_apps(defined: Iterable[AppFunctions], *, prune: bool = False) -> list[AppFunctions]:
    """What a deploy of these definitions makes current, one entry for each app of a workspace.

    Sandboxes are never deployed; each start of one prepares its own release. An
    app of nothing else is left out while another has something to deploy.
    """
    combined: dict[
        tuple[str | None, str], dict[tuple[DeploymentKind, str], WorkloadDefinition]
    ] = {}
    for app in defined:
        workloads = combined.setdefault((app.workspace, app.app), {})
        for workload in app.functions:
            if workload.kind is DeploymentKind.sandbox:
                continue
            key = (workload.kind, workload.resource_name)
            if workloads.setdefault(key, workload) is not workload:
                raise ProgramError(f"app {app.app} defines {key[0].value} {key[1]} twice")
    apps = [
        AppFunctions(name, tuple(workloads.values()), prune=prune, workspace=workspace)
        for (workspace, name), workloads in combined.items()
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
    "located",
    "program_references",
    "project_path",
]
