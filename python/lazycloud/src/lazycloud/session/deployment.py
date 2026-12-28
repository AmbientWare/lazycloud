from __future__ import annotations

import queue
import re
import threading
from collections.abc import Iterator, Mapping, Sequence
from contextlib import ExitStack
from contextvars import copy_context
from dataclasses import dataclass
from pathlib import Path
from typing import Any

from lazycloud._shared.ids import canonical_id
from lazycloud._shared.image_building.authoring import Architecture
from lazycloud._shared.resources import binary_size
from lazycloud._terminal.formatting import short_id
from lazycloud.abstractions.image import BuiltImage, Image
from lazycloud.clients.api import ApiClient, pages
from lazycloud.contracts.api import DeploymentRequest, WorkloadSpec
from lazycloud.control import ApiConnection
from lazycloud.exceptions import (
    AmbiguousWorkloadError,
    ApiError,
    DeploymentRefusedError,
    ImageBuildError,
    ProgramError,
    SdkError,
    WorkloadNotFoundError,
)
from lazycloud.programs import AppFunctions, WorkloadDefinition, WorkloadSource, located
from lazycloud.results import (
    Deployment,
    DeploymentPlan,
    ErrorCode,
    ImageInfo,
    Release,
    WorkloadInfo,
)
from lazycloud.session.calls import FunctionCaller
from lazycloud.session.task import Task
from lazycloud.source_sync import (
    SOURCE_IGNORE_FILE_WRITTEN_NOTICE,
    ensure_source_ignore_file,
    source_archive,
    source_files,
)
from lazycloud.terminal import Terminal, TerminalStep

MAX_IMAGE_PREPARATIONS = 4

_VERSIONED_NAME = re.compile(r"(?P<name>.+)-v(?P<version>[1-9][0-9]*)")


_PLANNED_SOURCE = "0" * 64
_PLANNED_IMAGE = "img_" + "0" * 24


def plan_app(
    target: AppFunctions,
    *,
    client: ApiClient,
    workspace: str,
    source_root: str | Path | None = None,
) -> DeploymentPlan:
    root = _source_directory(source_root)
    for function in target.functions:
        function.source(root)
    return _plan(target, client=client, workspace=workspace)


def _plan(target: AppFunctions, *, client: ApiClient, workspace: str) -> DeploymentPlan:
    if not target.functions and not target.prune:
        raise ProgramError(f"app {target.app} has nothing to deploy")
    images: dict[str | None, BuiltImage] = {}
    for image in (function.image for function in target.functions):
        if image._id is not None and image._id not in images:
            images[image._id] = _image_of_id(image, client=client, workspace=workspace)
    request = DeploymentRequest(
        workloads=[
            function.workload_spec(
                source_sha256=_PLANNED_SOURCE,
                image=images.get(function.image._id) or _planned_image(function.image),
            )
            for function in target.functions
        ],
        prune=target.prune,
    )
    try:
        plan = client.plan_deployment(workspace, target.app, request)
    except ApiError as exc:
        for function in target.functions:
            if exc.message.startswith(f"{function.label}: "):
                raise ApiError(
                    status_code=exc.status_code,
                    code=exc.code,
                    message=located(function.defined_at, exc.message),
                ) from exc
        raise
    places = {(item.kind.value, item.resource_name): item.defined_at for item in target.functions}
    for refusal in (refusal for item in plan.items for refusal in item.refusals or ()):
        place = places.get((refusal.kind.value, refusal.name), "")
        refusal.label = located(place, refusal.label)
    return plan


def _planned_image(image: Image) -> BuiltImage:
    return BuiltImage(image._architecture, _PLANNED_IMAGE, image._python_version)


def _image_of_id(image: Image, *, client: ApiClient, workspace: str) -> BuiltImage:
    from lazycloud.abstractions.image_build import resolve_image

    resolved = resolve_image(image, client, workspace)
    if resolved.image is None:
        raise ImageBuildError(resolved.verification.reason, image_id=image._id or "")
    return _built_image(resolved.image)


def _built_image(info: ImageInfo) -> BuiltImage:
    return BuiltImage(Architecture(info.architecture.value), info.id, info.python_version)


def refuse_planned(targets: Sequence[AppFunctions], *, client: ApiClient, workspace: str) -> None:
    refusals = [
        refusal
        for target in targets
        if target.functions or not target.prune
        for item in _plan(target, client=client, workspace=workspace).items
        for refusal in item.refusals or ()
    ]
    if refusals:
        raise DeploymentRefusedError(refusals)


class Workloads:
    """What is deployed in the workspace, in one app or in all of them.

    A `reference` is a workload's name or id. "add-v3" names version 3 of the workload add.
    """

    def __init__(self, app: str | None = None, *, workspace: str | None = None) -> None:
        self._app = app
        self._workspace = workspace
        self._connection = ApiConnection()

    def list(self) -> Iterator[WorkloadInfo]:
        """Every deployed workload."""
        client, workspace = self._session
        for page in pages(
            lambda cursor: client.list_workloads(
                workspace, app=self._app, limit=1000, cursor=cursor
            )
        ):
            yield from page.workloads

    def get(self, reference: str) -> WorkloadInfo:
        """A deployed workload, as it is at the version the reference names."""
        return self._find(reference)[0]

    def start(self, reference: str) -> WorkloadInfo:
        """Start a stopped workload, making the version the reference names its active one."""
        client, workspace = self._session
        found, version = self._resolve(reference)
        return client.start_workload(workspace, found.app, found.kind, found.name, version=version)

    def stop(self, reference: str) -> WorkloadInfo:
        """Stop a workload's containers and keep its versions."""
        client, workspace = self._session
        found = self._active(reference)
        return client.stop_workload(workspace, found.app, found.kind, found.name)

    def scale(self, reference: str, containers: int) -> WorkloadInfo:
        """Hold a workload at `containers` containers until the next scale."""
        client, workspace = self._session
        found = self._active(reference)
        return client.scale_workload(workspace, found.app, found.kind, found.name, containers)

    def delete(self, reference: str) -> WorkloadInfo:
        """Delete a workload and every version of it."""
        client, workspace = self._session
        found, version = self._resolve(reference)
        if version is not None:
            raise SdkError(
                f"{reference} names one version; delete {found.name} to delete every version"
            )
        return client.delete_workload(workspace, found.app, found.kind, found.name)

    def submit(self, reference: str, /, *args: Any, **kwargs: Any) -> Task:
        """Submit one task of a deployed function, whatever language it is written in."""
        client, workspace = self._session
        found, version = self._find(reference)
        caller = FunctionCaller(
            client,
            workspace,
            found.app,
            found.name,
            release_id=found.release_id if version is not None else None,
        )
        return caller.spawn([caller.input(args, kwargs)])[0]

    def _find(self, reference: str) -> tuple[WorkloadInfo, int | None]:
        found, version = self._resolve(reference)
        if version is None:
            return found, None
        client, workspace = self._session
        try:
            release = client.get_workload(
                workspace, found.app, found.kind, found.name, version=version
            ).release
        except ApiError as exc:
            if exc.code is ErrorCode.not_found:
                raise WorkloadNotFoundError(reference) from exc
            raise
        named: dict[str, Any] = {
            "version": version,
            "release_id": release.id,
            "deployed_at": release.created_at,
        }
        return found.model_copy(update=named), version

    def _active(self, reference: str) -> WorkloadInfo:
        found, version = self._resolve(reference)
        if version not in (None, found.version):
            raise SdkError(
                f"version {version} of {found.name} is not active; "
                f"name {found.name} for its active version"
            )
        return found

    def _resolve(self, reference: str) -> tuple[WorkloadInfo, int | None]:
        client, workspace = self._session
        return resolve_workload(client, workspace, reference, app=self._app)

    @property
    def _session(self) -> tuple[ApiClient, str]:
        return self._connection.session(self._workspace)


def deploy_functions(
    targets: Sequence[AppFunctions],
    *,
    client: ApiClient,
    workspace: str,
    source_root: str | Path | None = None,
    terminal: Terminal | None = None,
) -> list[Deployment]:
    terminal = terminal or Terminal(quiet=True)
    functions = [function for target in targets for function in target.functions]
    _ensure_databases(functions, client=client, workspace=workspace, terminal=terminal)
    refuse_planned(targets, client=client, workspace=workspace)
    prepared = _prepare_workloads(
        functions, client=client, workspace=workspace, source_root=source_root, terminal=terminal
    )
    specs = {function: workload.spec for function, workload in prepared.items()}
    prune_after_every_app_adds = len(targets) > 1 and any(target.prune for target in targets)
    deployments = _add_workloads(
        targets,
        specs,
        client=client,
        workspace=workspace,
        terminal=terminal,
        prune_after_every_app_adds=prune_after_every_app_adds,
    )
    _prune_omitted_workloads(
        targets,
        specs,
        deployments,
        client=client,
        workspace=workspace,
        terminal=terminal,
        prune_after_every_app_adds=prune_after_every_app_adds,
    )
    return [deployment for deployment in deployments if deployment is not None]


def _deployment_request(
    target: AppFunctions, specs: Mapping[int, WorkloadSpec], *, prune: bool
) -> DeploymentRequest:
    return DeploymentRequest(
        workloads=[specs[id(function)] for function in target.functions], prune=prune
    )


def _add_workloads(
    targets: Sequence[AppFunctions],
    specs: Mapping[int, WorkloadSpec],
    *,
    client: ApiClient,
    workspace: str,
    terminal: Terminal,
    prune_after_every_app_adds: bool,
) -> list[Deployment | None]:
    deployments: list[Deployment | None] = []
    for target in targets:
        if prune_after_every_app_adds and not target.functions:
            deployments.append(None)
            continue
        prune = target.prune and not prune_after_every_app_adds
        with ExitStack() as stack:
            steps = [
                stack.enter_context(terminal.step("Runtime", function.resource_name))
                for function in target.functions
            ]
            deployment = client.deploy_app(
                workspace, target.app, _deployment_request(target, specs, prune=prune)
            )
            releases = {(item.spec.kind, item.name): item for item in deployment.releases}
            for function, step in zip(target.functions, steps, strict=True):
                spec = specs[id(function)]
                _runtime_done(step, spec.name, releases[spec.kind, spec.name])
        deployments.append(deployment)
    return deployments


def _prune_omitted_workloads(
    targets: Sequence[AppFunctions],
    specs: Mapping[int, WorkloadSpec],
    deployments: list[Deployment | None],
    *,
    client: ApiClient,
    workspace: str,
    terminal: Terminal,
    prune_after_every_app_adds: bool,
) -> None:
    for n, target in enumerate(targets):
        if not target.prune:
            continue
        with terminal.step("Prune", target.app) as step:
            if prune_after_every_app_adds:
                deployments[n] = client.deploy_app(
                    workspace, target.app, _deployment_request(target, specs, prune=True)
                )
            done = deployments[n]
            assert done is not None
            versions = "version" if done.removed_versions == 1 else "versions"
            step.done(f"{done.removed_versions} {versions} deleted")


def prepare_release(
    function: WorkloadDefinition,
    *,
    client: ApiClient,
    workspace: str,
    terminal: Terminal | None = None,
) -> Release:
    terminal = terminal or Terminal(quiet=True)
    spec = prepare_workload(function, client=client, workspace=workspace, terminal=terminal).spec
    with terminal.step("Runtime", function.resource_name) as step:
        release = client.prepare_release(workspace, function.app, spec)
        _runtime_done(step, function.resource_name, release)
    return release


@dataclass(frozen=True, slots=True)
class PreparedWorkload:
    spec: WorkloadSpec
    source: WorkloadSource
    architecture: Architecture


def prepare_workload(
    workload: WorkloadDefinition,
    *,
    client: ApiClient,
    workspace: str,
    source_root: str | Path | None = None,
    terminal: Terminal,
) -> PreparedWorkload:
    _ensure_databases([workload], client=client, workspace=workspace, terminal=terminal)
    refuse_planned([AppFunctions(workload.app, (workload,))], client=client, workspace=workspace)
    return _prepare_workloads(
        [workload], client=client, workspace=workspace, source_root=source_root, terminal=terminal
    )[id(workload)]


def resolve_workload(
    client: ApiClient, workspace: str, reference: str, *, app: str | None = None
) -> tuple[WorkloadInfo, int | None]:
    workload_id = canonical_id(reference)
    if workload_id is None:
        named = _workload_named(client, workspace, reference, app)
    else:
        found = client.list_workloads(workspace, app=app, workload_id=workload_id).workloads
        named = found[0] if found else None
    if named is not None:
        return named, None
    versioned = _VERSIONED_NAME.fullmatch(reference)
    if versioned is not None:
        named = _workload_named(client, workspace, versioned["name"], app)
        if named is not None:
            return named, int(versioned["version"])
    raise WorkloadNotFoundError(reference)


def _workload_named(
    client: ApiClient, workspace: str, name: str, app: str | None
) -> WorkloadInfo | None:
    matches = client.list_workloads(workspace, app=app, name=name).workloads
    if len(matches) > 1:
        raise AmbiguousWorkloadError(name, sorted(item.app for item in matches))
    return matches[0] if matches else None


def _ensure_databases(
    functions: Sequence[WorkloadDefinition],
    *,
    client: ApiClient,
    workspace: str,
    terminal: Terminal,
) -> None:
    declared = [database for function in functions for database in function.declared_databases()]
    if not declared:
        return
    from lazycloud.abstractions.database import ensure_databases
    from lazycloud.clients.databases import DatabasesClient

    ensure_databases(declared, client=DatabasesClient(client, workspace), terminal=terminal)


def _source_directory(source_root: str | Path | None) -> Path:
    root = Path(source_root or ".").expanduser().resolve()
    if not root.is_dir():
        raise ProgramError(f"source root is not a directory: {root}")
    return root


def _prepare_workloads(
    functions: Sequence[WorkloadDefinition],
    *,
    client: ApiClient,
    workspace: str,
    source_root: str | Path | None,
    terminal: Terminal,
) -> dict[int, PreparedWorkload]:
    root = _source_directory(source_root)
    sources = {id(function): function.source(root) for function in functions}
    images = _prepare_images(functions, client=client, workspace=workspace, terminal=terminal)
    if any(source.tree for source in sources.values()) and ensure_source_ignore_file(root):
        terminal.detail(SOURCE_IGNORE_FILE_WRITTEN_NOTICE)
    stored: dict[tuple[WorkloadSource, Architecture | None], str] = {}
    prepared: dict[int, PreparedWorkload] = {}
    for function in functions:
        source, image = sources[id(function)], images[id(function)]
        key = (source, image.architecture if source.program is not None else None)
        if key not in stored:
            stored[key] = _upload_source(
                client,
                workspace=workspace,
                root=root,
                source=source,
                architecture=image.architecture,
                terminal=terminal,
            )
        prepared[id(function)] = PreparedWorkload(
            spec=function.workload_spec(source_sha256=stored[key], image=image),
            source=source,
            architecture=image.architecture,
        )
    return prepared


def _prepare_images(
    functions: Sequence[WorkloadDefinition],
    *,
    client: ApiClient,
    workspace: str,
    terminal: Terminal,
) -> dict[int, BuiltImage]:
    from lazycloud.abstractions.image_build import ImageBuildOperation

    architectures = _machine_architectures(functions, client=client, workspace=workspace)
    distinct: dict[str, Image] = {}
    keys: dict[int, str] = {}
    for function in functions:
        image = function.image
        if function.machine in architectures:
            image = image._on(architectures[function.machine])
        key = image._id or image._definition().model_dump_json()
        distinct.setdefault(key, image)
        keys[id(function)] = key

    def build(image: Image) -> BuiltImage:
        with ImageBuildOperation(image, client, workspace, terminal) as operation:
            operation.verify()
            return _built_image(operation.finish())

    finished: queue.SimpleQueue[tuple[str, BuiltImage | None, BaseException | None]] = (
        queue.SimpleQueue()
    )

    def run(key: str, image: Image) -> None:
        try:
            finished.put((key, build(image), None))
        except BaseException as error:
            finished.put((key, None, error))

    waiting = list(distinct.items())
    results: dict[str, BuiltImage] = {}

    def start_next() -> None:
        key, image = waiting.pop(0)
        threading.Thread(
            target=copy_context().run,
            args=(run, key, image),
            name="deployment-image",
            daemon=True,
        ).start()

    for _ in range(min(MAX_IMAGE_PREPARATIONS, len(waiting))):
        start_next()
    while len(results) < len(distinct):
        key, result, error = finished.get()
        if error is not None:
            raise error
        assert result is not None
        results[key] = result
        if waiting:
            start_next()
    return {function_id: results[key] for function_id, key in keys.items()}


def _machine_architectures(
    functions: Sequence[WorkloadDefinition], *, client: ApiClient, workspace: str
) -> dict[str | None, Architecture]:
    pinned = {
        function.machine
        for function in functions
        if function.machine and function.image._follows_machine
    }
    if not pinned:
        return {}
    from lazycloud.clients.compute import ComputeApi

    return {
        machine.name: Architecture(machine.architecture.value)
        for machine in ComputeApi(client).machines(workspace)
        if machine.name in pinned and machine.architecture is not None
    }


def _runtime_done(step: TerminalStep, name: str, release: Release) -> None:
    step.done(f"{name} · {short_id(release.id)}")


def _upload_source(
    client: ApiClient,
    *,
    workspace: str,
    root: Path,
    source: WorkloadSource,
    architecture: Architecture,
    terminal: Terminal,
) -> str:
    holds_files = source.tree or source.program is not None
    with (terminal if holds_files else Terminal(quiet=True)).step(
        "Source", "collecting files"
    ) as step:
        built: Mapping[str, Path] = {}
        if source.program is not None:
            step.update(f"building for linux/{architecture.value}")
            built = source.program.build(architecture)
        tree = (
            source_files(root, archive_prefix=source.prefix, progress=step.update)
            if source.tree
            else {}
        )
        with source_archive({**tree, **built}, progress=step.update) as archive:
            plural = "s" if len(archive.files) != 1 else ""
            description = f"{len(archive.files):,} file{plural}, {binary_size(archive.size)}"
            step.update(f"syncing {description}")
            client.store_source(
                workspace,
                archive.sha256,
                archive.path,
                progress=lambda completed: step.update(
                    f"syncing {min(100, completed * 100 // archive.size):3}% · {description}"
                ),
            )
            step.done(description)
            return archive.sha256


__all__ = [
    "PreparedWorkload",
    "Workloads",
    "deploy_functions",
    "plan_app",
    "prepare_release",
    "prepare_workload",
    "resolve_workload",
]
