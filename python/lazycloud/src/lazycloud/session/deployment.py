from __future__ import annotations

import queue
import re
import threading
from collections.abc import Mapping, Sequence
from contextlib import ExitStack
from contextvars import copy_context
from dataclasses import dataclass
from itertools import islice
from pathlib import Path
from typing import TYPE_CHECKING
from uuid import UUID

from lazycloud._shared.image_building.authoring import LinuxArchitecture
from lazycloud._shared.resources import binary_size
from lazycloud._terminal.formatting import short_id
from lazycloud.clients.api import ApiClient, ApiError, pages
from lazycloud.contracts.api import Deployment as AppDeployment
from lazycloud.contracts.api import (
    DeploymentPlanRequest,
    DeploymentPlanWorkload,
    DeploymentRefusal,
    DeploymentRequest,
    Release,
    Workload,
    WorkloadSpec,
)
from lazycloud.control import api_client, require_workspace, resolve_control_client_config
from lazycloud.exceptions import (
    AmbiguousDeploymentError,
    DeploymentNotFoundError,
    SdkError,
)
from lazycloud.programs import AppFunctions, WorkloadDefinition, WorkloadSource
from lazycloud.session.calls import FunctionCaller
from lazycloud.session.task import (
    TERMINAL_STATUSES,
    Task,
    TaskSubscription,
    outcome_error,
)
from lazycloud.source_sync import (
    SOURCE_IGNORE_FILE_WRITTEN_NOTICE,
    ensure_source_ignore_file,
    source_archive,
    source_files,
)
from lazycloud.terminal import Terminal, TerminalStep

if TYPE_CHECKING:
    from lazycloud.abstractions.image import Image, ImageBuildResult

MAX_IMAGE_PREPARATIONS = 4

_VERSIONED_NAME = re.compile(r"(?P<name>.+)-v(?P<version>[1-9][0-9]*)")


class DeploymentOperationError(SdkError):
    pass


class ImageBuildError(DeploymentOperationError):
    pass


class DeploymentRefusedError(DeploymentOperationError):
    def __init__(self, refusals: Sequence[DeploymentRefusal]) -> None:
        self.refusals = list(refusals)
        super().__init__("\n".join(refusal_line(refusal) for refusal in self.refusals))


def refusal_line(refusal: DeploymentRefusal) -> str:
    return f"{refusal.kind.value} {refusal.name}: {refusal.message}; {refusal.remedy}"


_PLANNED_SOURCE = "0" * 64
_PLANNED_IMAGE = "img_" + "0" * 24
_PLANNED_FIELDS = {"kind", "name", "resources", "autoscaler", "placement", "disks", "secrets"}


def plan_request(target: AppFunctions, *, name: str | None = None) -> DeploymentPlanRequest:
    if not target.functions and not target.prune:
        raise DeploymentOperationError(f"app {target.app} has no functions to deploy")
    return DeploymentPlanRequest(
        workloads=[plan_workload(function, name=name) for function in target.functions],
        prune=target.prune,
    )


def plan_workload(
    function: WorkloadDefinition, *, name: str | None = None
) -> DeploymentPlanWorkload:
    from lazycloud.abstractions.image import ImageBuildResult

    spec = function.workload_spec(
        source_sha256=_PLANNED_SOURCE,
        image=ImageBuildResult(
            success=True, architecture=function.image.architecture, image_id=_PLANNED_IMAGE
        ),
    )
    planned = spec.model_dump(mode="json", include=_PLANNED_FIELDS, exclude_unset=True)
    if spec.pod is not None:
        planned["pod_kind"] = spec.pod.kind.value
    return DeploymentPlanWorkload.model_validate({**planned, "name": name or spec.name})


def refuse_planned(targets: Sequence[AppFunctions], *, client: ApiClient, workspace: str) -> None:
    refusals = [
        refusal
        for target in targets
        if target.functions or not target.prune
        for item in client.plan_deployment(workspace, target.app, plan_request(target)).items
        for refusal in item.refusals or ()
    ]
    if refusals:
        raise DeploymentRefusedError(refusals)


class WorkloadVersion(Workload):
    pass


@dataclass(frozen=True, slots=True)
class DeploymentReference:
    deployment: Workload
    version: int | None = None


@dataclass(frozen=True, slots=True)
class DeploymentSubmission:
    task: Task

    @property
    def task_id(self) -> str:
        return self.task.task_id

    @property
    def output(self) -> str:
        return self.task.output()

    @property
    def done(self) -> bool:
        return self.task.get().status in TERMINAL_STATUSES

    @property
    def exit_code(self) -> int | None:
        return None

    def result(self, *, wait: bool = False) -> object:
        result = self.task.result(wait=wait)
        if (error := outcome_error(result.task)) is not None:
            raise DeploymentOperationError(f"deployment {error}") from error
        return result.value.value if result.value is not None else None

    def subscribe(self) -> TaskSubscription:
        return self.task.subscribe()


@dataclass(slots=True)
class Deployment:
    """A deployed workload, as `DeploymentClient.handle` finds it."""

    deployment: Workload
    client: DeploymentClient

    @property
    def id(self) -> str:
        return str(self.deployment.id)

    @property
    def name(self) -> str:
        return self.deployment.name

    @property
    def stub_id(self) -> str:
        """The release calls run on: the active one, or the version the reference named."""
        release = self.deployment.release_id
        return str(release) if release is not None else ""

    def submit(
        self, *args: object, kwargs: dict[str, object] | None = None
    ) -> DeploymentSubmission:
        return self.client.submit(self.deployment, *args, kwargs=kwargs)

    def subscribe(self, *args: object, kwargs: dict[str, object] | None = None) -> TaskSubscription:
        return self.submit(*args, kwargs=kwargs).subscribe()


@dataclass(slots=True)
class DeploymentClient:
    workspace: str | None = None
    client: ApiClient | None = None

    def list(
        self, *, app: str | None = None, name: str | None = None, limit: int = 100
    ) -> list[Workload]:
        client, workspace = self._session()
        found = (
            item
            for page in pages(
                lambda cursor: client.list_workloads(
                    workspace, app=app, name=name, limit=min(1000, limit), cursor=cursor
                )
            )
            for item in page.workloads
        )
        return list(islice(found, limit))

    def get(self, deployment_id_or_name: str, *, app: str | None = None) -> Workload:
        """A deployed workload; for `add-v3`, its `add` at version 3, which `submit` then calls."""
        client, workspace = self._session()
        found = resolve_deployment(client, workspace, deployment_id_or_name, app=app)
        if found.version is None:
            return found.deployment
        workload = found.deployment
        try:
            release = client.get_workload(
                workspace, workload.app, workload.kind, workload.name, version=found.version
            ).release
        except ApiError as exc:
            if exc.status_code == 404:
                raise DeploymentNotFoundError(workload.name, version=found.version) from exc
            raise
        return WorkloadVersion.model_validate(
            {
                **workload.model_dump(),
                "version": found.version,
                "release_id": release.id,
                "deployed_at": release.created_at,
            }
        )

    def handle(self, deployment_id_or_name: str) -> Deployment:
        return Deployment(deployment=self.get(deployment_id_or_name), client=self)

    def stop(self, deployment_id_or_name: str, *, app: str | None = None) -> Workload:
        client, workspace = self._session()
        deployment = self._active(client, workspace, deployment_id_or_name, app, "stop")
        return client.stop_workload(workspace, deployment.app, deployment.kind, deployment.name)

    def start(self, deployment_id_or_name: str, *, app: str | None = None) -> Workload:
        client, workspace = self._session()
        reference = resolve_deployment(client, workspace, deployment_id_or_name, app=app)
        deployment = reference.deployment
        return client.start_workload(
            workspace, deployment.app, deployment.kind, deployment.name, version=reference.version
        )

    def scale(
        self, deployment_id_or_name: str, containers: int, *, app: str | None = None
    ) -> Workload:
        client, workspace = self._session()
        deployment = self._active(client, workspace, deployment_id_or_name, app, "scale")
        return client.scale_workload(
            workspace, deployment.app, deployment.kind, deployment.name, containers
        )

    def delete(self, deployment_id_or_name: str, *, app: str | None = None) -> Workload:
        client, workspace = self._session()
        reference = resolve_deployment(client, workspace, deployment_id_or_name, app=app)
        if reference.version is not None:
            msg = (
                f"{deployment_id_or_name} names one version; delete "
                f"{reference.deployment.name} to remove the deployment and every version"
            )
            raise DeploymentOperationError(msg)
        deployment = reference.deployment
        return client.delete_workload(workspace, deployment.app, deployment.kind, deployment.name)

    def _active(
        self, client: ApiClient, workspace: str, reference: str, app: str | None, action: str
    ) -> Workload:
        resolved = resolve_deployment(client, workspace, reference, app=app)
        deployment = resolved.deployment
        if resolved.version is not None and resolved.version != deployment.version:
            msg = (
                f"version {resolved.version} of {deployment.name} is not active; "
                f"{action} {deployment.name} to {action} its active version"
            )
            raise DeploymentOperationError(msg)
        return deployment

    def submit(
        self,
        deployment: Workload | str,
        *args: object,
        kwargs: dict[str, object] | None = None,
    ) -> DeploymentSubmission:
        client, workspace = self._session()
        selected = self.get(deployment) if isinstance(deployment, str) else deployment
        caller = FunctionCaller(
            client,
            workspace,
            selected.app,
            selected.name,
            read=lambda value: value,
            release_id=selected.release_id if isinstance(selected, WorkloadVersion) else None,
        )
        (call,) = caller.spawn([caller.input(args, kwargs or {})])
        return DeploymentSubmission(call.task)

    def _session(self) -> tuple[ApiClient, str]:
        config = resolve_control_client_config(workspace=self.workspace)
        if self.client is None:
            self.client = api_client(config)
        return self.client, require_workspace(config)


def deploy_functions(
    targets: Sequence[AppFunctions],
    *,
    client: ApiClient,
    workspace: str,
    source_root: str | Path | None = None,
    terminal: Terminal | None = None,
) -> list[AppDeployment]:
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
) -> list[AppDeployment | None]:
    deployments: list[AppDeployment | None] = []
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
            try:
                deployment = client.deploy_app(
                    workspace, target.app, _deployment_request(target, specs, prune=prune)
                )
            except ApiError as exc:
                if exc.refusals:
                    raise DeploymentRefusedError(exc.refusals) from exc
                raise
            releases = {(item.spec.kind, item.name): item for item in deployment.releases}
            for function, step in zip(target.functions, steps, strict=True):
                spec = specs[id(function)]
                _runtime_done(step, spec.name, releases[spec.kind, spec.name])
        deployments.append(deployment)
    return deployments


def _prune_omitted_workloads(
    targets: Sequence[AppFunctions],
    specs: Mapping[int, WorkloadSpec],
    deployments: list[AppDeployment | None],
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
            step.done(f"{done.removed_versions} deployment versions removed")


def prepare_release(
    function: WorkloadDefinition,
    *,
    client: ApiClient,
    workspace: str,
    source_root: str | Path | None = None,
    terminal: Terminal | None = None,
) -> Release:
    terminal = terminal or Terminal(quiet=True)
    spec = prepare_workload(
        function, client=client, workspace=workspace, source_root=source_root, terminal=terminal
    ).spec
    with terminal.step("Runtime", function.resource_name) as step:
        try:
            release = client.prepare_release(workspace, function._app_slug, spec)
        except ApiError as exc:
            if exc.refusals:
                raise DeploymentRefusedError(exc.refusals) from exc
            raise
        _runtime_done(step, function.resource_name, release)
    return release


@dataclass(frozen=True, slots=True)
class PreparedWorkload:
    spec: WorkloadSpec
    source: WorkloadSource
    architecture: LinuxArchitecture


def prepare_workload(
    workload: WorkloadDefinition,
    *,
    client: ApiClient,
    workspace: str,
    source_root: str | Path | None = None,
    terminal: Terminal,
) -> PreparedWorkload:
    _ensure_databases([workload], client=client, workspace=workspace, terminal=terminal)
    refuse_planned(
        [AppFunctions(workload._app_slug, (workload,))], client=client, workspace=workspace
    )
    return _prepare_workloads(
        [workload], client=client, workspace=workspace, source_root=source_root, terminal=terminal
    )[id(workload)]


def resolve_deployment(
    client: ApiClient, workspace: str, reference: str, *, app: str | None = None
) -> DeploymentReference:
    try:
        workload_id = UUID(reference)
    except ValueError:
        named = _deployment_named(client, workspace, reference, app)
    else:
        found = client.list_workloads(workspace, app=app, workload_id=workload_id).workloads
        named = found[0] if found else None
    if named is not None:
        return DeploymentReference(named)
    versioned = _VERSIONED_NAME.fullmatch(reference)
    if versioned is not None:
        named = _deployment_named(client, workspace, versioned["name"], app)
        if named is not None:
            return DeploymentReference(named, int(versioned["version"]))
    raise DeploymentNotFoundError(reference)


def _deployment_named(
    client: ApiClient, workspace: str, name: str, app: str | None
) -> Workload | None:
    matches = client.list_workloads(workspace, app=app, name=name).workloads
    if len(matches) > 1:
        raise AmbiguousDeploymentError(name, sorted(item.app for item in matches))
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


def _prepare_workloads(
    functions: Sequence[WorkloadDefinition],
    *,
    client: ApiClient,
    workspace: str,
    source_root: str | Path | None,
    terminal: Terminal,
) -> dict[int, PreparedWorkload]:
    root = Path(source_root or ".").expanduser().resolve()
    if not root.is_dir():
        raise DeploymentOperationError(f"deployment source root is not a directory: {root}")
    sources = {id(function): function.source(root) for function in functions}
    images = _prepare_images(functions, client=client, workspace=workspace, terminal=terminal)
    if any(source.tree for source in sources.values()) and ensure_source_ignore_file(root):
        terminal.detail(SOURCE_IGNORE_FILE_WRITTEN_NOTICE)
    stored: dict[tuple[WorkloadSource, LinuxArchitecture | None], str] = {}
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
) -> dict[int, ImageBuildResult]:
    architectures = _machine_architectures(functions, client=client, workspace=workspace)
    distinct: dict[str, Image] = {}
    keys: dict[int, str] = {}
    for function in functions:
        image = function.image
        if function.machine in architectures:
            image = image.on(architectures[function.machine])
        key = image.explicit_image_id or image.definition().model_dump_json()
        distinct.setdefault(key, image)
        keys[id(function)] = key

    def build(image: Image) -> ImageBuildResult:
        result = image.build(client, workspace=workspace, terminal=terminal)
        if not result.success:
            build = f" build {result.build_id}" if result.build_id else ""
            image_name = f" {result.image_id}" if result.image_id else ""
            error = result.error or "unknown error"
            if build and terminal.enabled:
                error = error.partition("\n")[0]
            msg = f"image{image_name}{build} failed: {error}"
            raise ImageBuildError(msg)
        return result

    finished: queue.SimpleQueue[tuple[str, ImageBuildResult | None, BaseException | None]] = (
        queue.SimpleQueue()
    )

    def run(key: str, image: Image) -> None:
        try:
            finished.put((key, build(image), None))
        except BaseException as error:
            finished.put((key, None, error))

    waiting = list(distinct.items())
    results: dict[str, ImageBuildResult] = {}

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
) -> dict[str | None, LinuxArchitecture]:
    pinned = {
        function.machine
        for function in functions
        if function.machine and function.image.follows_machine
    }
    if not pinned:
        return {}
    from lazycloud.clients.compute import ComputeApi

    return {
        machine.name: LinuxArchitecture(machine.architecture.value)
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
    architecture: LinuxArchitecture,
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
    "Deployment",
    "DeploymentClient",
    "DeploymentOperationError",
    "DeploymentReference",
    "DeploymentSubmission",
    "PreparedWorkload",
    "WorkloadVersion",
    "deploy_functions",
    "prepare_release",
    "prepare_workload",
    "resolve_deployment",
]
