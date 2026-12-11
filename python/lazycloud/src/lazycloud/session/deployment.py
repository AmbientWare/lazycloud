from __future__ import annotations

import hashlib
import io
import queue
import re
import threading
import zipfile
from collections.abc import Callable, Mapping, Sequence
from contextlib import ExitStack
from contextvars import copy_context
from dataclasses import dataclass
from itertools import islice
from pathlib import Path
from typing import TYPE_CHECKING, Any, Protocol
from uuid import UUID

from lazycloud._shared.image_building.authoring import LinuxArchitecture
from lazycloud._terminal.formatting import short_id
from lazycloud.clients.api import ApiClient, ApiError, pages
from lazycloud.contracts.api import Deployment as AppDeployment
from lazycloud.contracts.api import (
    DeploymentPlanRequest,
    DeploymentPlanWorkload,
    DeploymentRefusal,
    DeploymentRequest,
    Release,
    SourceUploadRequest,
    SubmitTasksRequest,
    Workload,
    WorkloadSpec,
)
from lazycloud.control import api_client, require_workspace, resolve_control_client_config
from lazycloud.exceptions import (
    AmbiguousDeploymentError,
    DeploymentNotFoundError,
    SdkError,
)
from lazycloud.references import (
    HandlerReferenceError,
    source_root_handler_reference,
)
from lazycloud.session.task import (
    TERMINAL_STATUSES,
    Task,
    TaskSubscription,
    decode_payload,
    parent_task_id,
    task_input,
)
from lazycloud.source_sync import (
    SOURCE_IGNORE_FILE_WRITTEN_NOTICE,
    SourcePackageArchive,
    build_source_package_archive,
    ensure_source_ignore_file,
)
from lazycloud.terminal import Terminal, TerminalStep, humanize_bytes

if TYPE_CHECKING:
    from lazycloud.abstractions.database import DatabaseUse
    from lazycloud.abstractions.image import Image, ImageBuildResult

MAX_IMAGE_PREPARATIONS = 4

_VERSIONED_NAME = re.compile(r"(?P<name>.+)-v(?P<version>[1-9][0-9]*)")


class WorkloadDefinition(Protocol):
    _app_slug: str
    image: Image
    machine: str | None
    databases: list[DatabaseUse]

    @property
    def terminal(self) -> Terminal | None: ...

    @terminal.setter
    def terminal(self, value: Terminal | None) -> None: ...

    @property
    def resource_name(self) -> str: ...

    def handler_reference(self) -> str | None: ...

    def workload_spec(
        self, *, handler: Any, source_sha256: str, image: ImageBuildResult
    ) -> WorkloadSpec: ...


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


@dataclass(frozen=True, slots=True)
class AppFunctions:
    app: str
    functions: tuple[WorkloadDefinition, ...]
    prune: bool = False


_PLANNED_SOURCE = "0" * 64
_PLANNED_IMAGE = "img_" + "0" * 24
_PLANNED_FIELDS = {"kind", "name", "resources", "autoscaler", "placement", "disks", "secrets"}


def plan_request(target: AppFunctions, *, name: str | None = None) -> DeploymentPlanRequest:
    return DeploymentPlanRequest(
        workloads=[plan_workload(function, name=name) for function in target.functions],
        prune=target.prune,
    )


def plan_workload(
    function: WorkloadDefinition, *, name: str | None = None
) -> DeploymentPlanWorkload:
    from lazycloud.abstractions.image import ImageBuildResult

    spec = function.workload_spec(
        handler=function.handler_reference(),
        source_sha256=_PLANNED_SOURCE,
        image=ImageBuildResult(success=True, image_id=_PLANNED_IMAGE, python_version="3.12"),
    )
    planned = spec.model_dump(mode="json", include=_PLANNED_FIELDS, exclude_unset=True)
    if spec.pod is not None:
        planned["pod_kind"] = spec.pod.kind.value
    return DeploymentPlanWorkload.model_validate({**planned, "name": name or spec.name})


def refuse_planned(targets: Sequence[AppFunctions], *, client: ApiClient, workspace: str) -> None:
    refusals = [
        refusal
        for target in targets
        if target.functions
        for item in client.plan_deployment(workspace, target.app, plan_request(target)).items
        for refusal in item.refusals or ()
    ]
    if refusals:
        raise DeploymentRefusedError(refusals)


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
        if not result.ok:
            detail = f": {result.error}" if result.error else ""
            raise DeploymentOperationError(
                f"deployment task {result.id} is {result.status.value}{detail}"
            )
        return decode_payload(result.value) if result.value is not None else None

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
        """The active release, which deployed calls run on."""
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
        client, workspace = self._session()
        return resolve_deployment(client, workspace, deployment_id_or_name, app=app).deployment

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
        parent = parent_task_id()
        request = SubmitTasksRequest(
            inputs=[task_input(args, kwargs or {}, workspace=workspace)],
            **({"parent_task_id": parent} if parent is not None else {}),
        )
        response = client.submit_tasks(workspace, selected.app, selected.name, request)
        return DeploymentSubmission(Task(str(response.tasks[0].id), workspace, client))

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
    specs = _workload_specs(
        functions, client=client, workspace=workspace, source_root=source_root, terminal=terminal
    )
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
            releases = {release.name: release for release in deployment.releases}
            for function, step in zip(target.functions, steps, strict=True):
                _runtime_done(step, function.resource_name, releases[function.resource_name])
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
    _ensure_databases([function], client=client, workspace=workspace, terminal=terminal)
    spec = _workload_specs(
        [function], client=client, workspace=workspace, source_root=source_root, terminal=terminal
    )[id(function)]
    with terminal.step("Runtime", function.resource_name) as step:
        try:
            release = client.prepare_release(workspace, function._app_slug, spec)
        except ApiError as exc:
            if exc.refusals:
                raise DeploymentRefusedError(exc.refusals) from exc
            raise
        _runtime_done(step, function.resource_name, release)
    return release


def prepare_spec(
    workload: WorkloadDefinition,
    *,
    client: ApiClient,
    workspace: str,
    source_root: str | Path | None = None,
    terminal: Terminal | None = None,
) -> tuple[WorkloadSpec, tuple[str, ...]]:
    terminal = terminal or Terminal(quiet=True)
    _ensure_databases([workload], client=client, workspace=workspace, terminal=terminal)
    spec = _workload_specs(
        [workload], client=client, workspace=workspace, source_root=source_root, terminal=terminal
    )[id(workload)]
    prefix = _source_placement(workload, Path(source_root or ".").expanduser().resolve())[1]
    return spec, prefix or ()


def resolve_deployment(
    client: ApiClient, workspace: str, reference: str, *, app: str | None = None
) -> DeploymentReference:
    try:
        workload_id = UUID(reference)
    except ValueError:
        named = _deployment_named(client, workspace, reference, app)
    else:
        found = client.list_workloads(workspace, workload_id=workload_id).workloads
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
    declared = [database for function in functions for database in function.databases]
    if not declared:
        return
    from lazycloud.abstractions.database import ensure_databases
    from lazycloud.clients.databases import DatabasesClient

    ensure_databases(declared, client=DatabasesClient(client, workspace), terminal=terminal)


def _workload_specs(
    functions: Sequence[WorkloadDefinition],
    *,
    client: ApiClient,
    workspace: str,
    source_root: str | Path | None,
    terminal: Terminal,
) -> dict[int, WorkloadSpec]:
    root = Path(source_root or ".").expanduser().resolve()
    if not root.is_dir():
        raise DeploymentOperationError(f"deployment source root is not a directory: {root}")
    placements = {id(function): _source_placement(function, root) for function in functions}
    images = _prepare_images(functions, client=client, workspace=workspace, terminal=terminal)
    prefixes = list(dict.fromkeys(prefix for _, prefix in placements.values()))
    if any(prefix is not None for prefix in prefixes) and ensure_source_ignore_file(root):
        terminal.detail(SOURCE_IGNORE_FILE_WRITTEN_NOTICE)
    sources: dict[tuple[str, ...] | None, str] = {}
    for prefix in prefixes:
        sources[prefix] = (
            _store_empty_source(client, workspace)
            if prefix is None
            else _upload_source(
                client, workspace=workspace, root=root, archive_prefix=prefix, terminal=terminal
            )
        )
    specs: dict[int, WorkloadSpec] = {}
    for function in functions:
        handler, prefix = placements[id(function)]
        specs[id(function)] = function.workload_spec(
            handler=handler, source_sha256=sources[prefix], image=images[id(function)]
        )
    return specs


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
            msg = f"image{image_name}{build} failed: {result.error or 'unknown error'}"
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
    """The architecture of each joined machine an image is to follow.

    A machine that has not joined has none yet, so its images are built for
    amd64.
    """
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


def _source_placement(
    function: WorkloadDefinition, root: Path
) -> tuple[str | None, tuple[str, ...] | None]:
    handler = function.handler_reference()
    if handler is None:
        return None, () if getattr(function, "sync_local_dir", True) else None
    try:
        reference = source_root_handler_reference(handler, root)
    except HandlerReferenceError as exc:
        raise DeploymentOperationError(str(exc)) from exc
    return reference.handler, reference.archive_prefix


def _store_empty_source(client: ApiClient, workspace: str) -> str:
    buffer = io.BytesIO()
    zipfile.ZipFile(buffer, "w").close()
    archive = buffer.getvalue()
    sha256 = hashlib.sha256(archive).hexdigest()
    client.store_source(workspace, sha256, archive)
    return sha256


def _upload_source(
    client: ApiClient,
    *,
    workspace: str,
    root: Path,
    archive_prefix: tuple[str, ...],
    terminal: Terminal,
) -> str:
    with (
        terminal.step("Source", "collecting files") as step,
        build_source_package_archive(
            root, archive_prefix=archive_prefix, progress=step.update
        ) as archive,
    ):
        plural = "s" if len(archive.files) != 1 else ""
        description = f"{len(archive.files):,} file{plural}, {humanize_bytes(archive.size)}"
        step.update(f"syncing {description}")
        _store_source(
            client,
            workspace,
            archive,
            progress=lambda completed: step.update(
                f"syncing {min(100, completed * 100 // archive.size):3}% · {description}"
            ),
        )
        step.done(description)
        return archive.sha256


def _store_source(
    client: ApiClient,
    workspace: str,
    archive: SourcePackageArchive,
    *,
    progress: Callable[[int], None],
) -> None:
    request = SourceUploadRequest(sha256=archive.sha256, size_bytes=archive.size)
    state = client.create_source_upload(workspace, request)
    if state.present:
        return
    if state.upload is None:
        msg = f"the API reported source {archive.sha256} missing without an upload target"
        raise DeploymentOperationError(msg)
    client.upload_source(state.upload, archive.path, progress=progress)
    if not client.create_source_upload(workspace, request).present:
        msg = f"source {archive.sha256} was not stored after its upload"
        raise DeploymentOperationError(msg)


__all__ = [
    "AppFunctions",
    "Deployment",
    "DeploymentClient",
    "DeploymentOperationError",
    "DeploymentReference",
    "DeploymentSubmission",
    "deploy_functions",
    "prepare_release",
    "prepare_spec",
    "resolve_deployment",
]
