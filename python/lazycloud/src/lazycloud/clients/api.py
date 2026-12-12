from __future__ import annotations

import time
from collections.abc import Callable, Generator, Iterator, Mapping, Sequence
from dataclasses import dataclass, field
from pathlib import Path
from typing import Literal, Protocol, TypeVar, overload
from urllib.parse import quote
from uuid import UUID

import httpx
from pydantic import BaseModel, ValidationError

from lazycloud._shared.client_version import (
    RECOMMENDED_CLIENT_VERSION_HEADER,
    client_version,
    report_client_version,
)
from lazycloud._shared.task_context import current_task_id
from lazycloud.config import settings
from lazycloud.contracts.api import (
    App,
    AppPage,
    AppUpdate,
    Container,
    ContainerLogEntry,
    ContainerPage,
    Deployment,
    DeploymentPlan,
    DeploymentPlanRequest,
    DeploymentRefusal,
    DeploymentRequest,
    DeviceLogin,
    DeviceLoginRequest,
    DeviceTokenRequest,
    DeviceTokenResponse,
    Error,
    ErrorCode,
    Image,
    ImageBuild,
    ImageBuildLogEntry,
    ImageDefinition,
    ImagePage,
    ImageResolution,
    LiveAppState,
    LogEntry,
    Me,
    Payload,
    Release,
    RunTaskRequest,
    ScaleRequest,
    Secret,
    SecretPage,
    SecretValue,
    SecretValueUpdate,
    SourceUpload,
    SourceUploadRequest,
    StartWorkloadRequest,
    StopTasksRequest,
    StopTasksResponse,
    SubmitTasksRequest,
    SubmitTasksResponse,
    Task,
    TaskPage,
    TaskRunEvent,
    TaskStatus,
    UploadTarget,
    WaitTasksRequest,
    WaitTasksResponse,
    Webhook,
    WebhookCreate,
    WebhookDelivery,
    WebhookDeliveryPage,
    WebhookEvent,
    WebhookPage,
    WebhookUpdate,
    Workload,
    WorkloadDetail,
    WorkloadKind,
    WorkloadPage,
    WorkloadSpec,
    Workspace,
    WorkspaceRequest,
)
from lazycloud.exceptions import SdkError

ModelT = TypeVar("ModelT", bound=BaseModel)
T = TypeVar("T")

_WAIT_READ_MARGIN_SECONDS = 15.0
_SOURCE_UPLOAD_TIMEOUT_SECONDS = 600.0
_UPLOAD_CHUNK_BYTES = 1024 * 1024


_LOG_HEARTBEAT_WINDOW_SECONDS = 45.0

_CONTAINER_BASE_URL = "http://container"
TASK_HEADER = "LazyCloud-Task"


class ApiError(SdkError):
    def __init__(
        self,
        *,
        status_code: int,
        code: ErrorCode | None,
        message: str,
        refusals: list[DeploymentRefusal] | None = None,
        url: str = "",
    ) -> None:
        self.status_code = status_code
        self.code = code
        self.message = message
        self.url = url
        self.refusals = refusals or []
        label = code.value if code is not None else f"HTTP {status_code}"
        super().__init__(f"{label}: {message}")


class ApiConnectionError(SdkError):
    def __init__(self, method: str, path: str, reason: str) -> None:
        self.method = method
        self.path = path
        self.reason = reason
        super().__init__(f"{method} {path}: {reason}")


class CursorPage(Protocol):
    @property
    def next_cursor(self) -> str | None: ...


PageT = TypeVar("PageT", bound=CursorPage)


def pages(fetch: Callable[[str | None], PageT]) -> Iterator[PageT]:
    cursor: str | None = None
    while True:
        page = fetch(cursor)
        yield page
        if not page.next_cursor:
            return
        cursor = page.next_cursor


@dataclass
class ApiClient:
    endpoint: str
    token: str | None = field(default=None, repr=False)
    timeout_seconds: float = 30.0
    container_api: str | None = None
    _http: httpx.Client | None = field(default=None, init=False, repr=False)

    def close(self) -> None:
        if self._http is not None:
            self._http.close()
            self._http = None

    def __enter__(self) -> ApiClient:
        return self

    def __exit__(self, *exc: object) -> None:
        self.close()

    def me(self) -> Me:
        return self._send(Me, "GET", "/v1/me")

    def start_device_login(self, client_name: str) -> DeviceLogin:
        return self._send(
            DeviceLogin,
            "POST",
            "/v1/device-codes",
            body=DeviceLoginRequest(client_name=client_name),
        )

    def poll_device_login(self, device_code: str) -> DeviceTokenResponse:
        return self._send(
            DeviceTokenResponse,
            "POST",
            "/v1/device-codes/token",
            body=DeviceTokenRequest(device_code=device_code),
        )

    def get_workspace(self, name: str) -> Workspace:
        return self._send(Workspace, "GET", workspace_path(name))

    def create_workspace(self, name: str, *, cloud: Literal["aws"] | None = None) -> Workspace:
        request = WorkspaceRequest(name=name, cloud=cloud) if cloud else WorkspaceRequest(name=name)
        return self._send(Workspace, "POST", "/v1/workspaces", body=request)

    def rename_workspace(self, name: str, new_name: str) -> Workspace:
        return self._send(
            Workspace,
            "PATCH",
            workspace_path(name),
            body=WorkspaceRequest(name=new_name),
        )

    def delete_workspace(self, name: str) -> Workspace:
        return self._send(Workspace, "DELETE", workspace_path(name))

    def create_source_upload(self, workspace: str, request: SourceUploadRequest) -> SourceUpload:
        return self._send(
            SourceUpload,
            "POST",
            workspace_path(workspace, "sources"),
            body=request,
        )

    def upload_source(
        self,
        target: UploadTarget,
        archive: Path | bytes,
        *,
        progress: Callable[[int], None] | None = None,
    ) -> None:
        size = len(archive) if isinstance(archive, bytes) else archive.stat().st_size
        headers = {**target.headers, "Content-Length": str(size)}

        def chunks(path: Path) -> Iterator[bytes]:
            sent = 0
            with path.open("rb") as source:
                while chunk := source.read(_UPLOAD_CHUNK_BYTES):
                    yield chunk
                    sent += len(chunk)
                    if progress is not None:
                        progress(sent)

        try:
            response = httpx.request(
                target.method,
                target.url,
                headers=headers,
                content=archive if isinstance(archive, bytes) else chunks(archive),
                timeout=httpx.Timeout(self.timeout_seconds, write=_SOURCE_UPLOAD_TIMEOUT_SECONDS),
            )
        except httpx.HTTPError as exc:
            raise ApiConnectionError(
                "PUT", "source upload", str(exc) or type(exc).__name__
            ) from exc
        if response.status_code >= 300:
            raise ApiError(
                status_code=response.status_code,
                code=None,
                message=f"source upload was rejected: {response.text[:500]}",
            )

    def store_source(self, workspace: str, sha256: str, archive: Path | bytes) -> bool:
        size = len(archive) if isinstance(archive, bytes) else archive.stat().st_size
        request = SourceUploadRequest(sha256=sha256, size_bytes=size)
        state = self.create_source_upload(workspace, request)
        if state.present:
            return False
        if state.upload is None:
            raise ApiError(
                status_code=200,
                code=None,
                message=f"source {sha256} is missing and the API gave no upload target",
            )
        self.upload_source(state.upload, archive)
        if not self.create_source_upload(workspace, request).present:
            raise ApiError(
                status_code=200,
                code=None,
                message=f"source {sha256} was not stored after its upload",
            )
        return True

    def deploy_app(self, workspace: str, app: str, request: DeploymentRequest) -> Deployment:
        return self._send(
            Deployment,
            "POST",
            workspace_path(workspace, "apps", app, "deployments"),
            body=request,
        )

    def submit_tasks(
        self, workspace: str, app: str, function: str, request: SubmitTasksRequest
    ) -> SubmitTasksResponse:
        return self._send(
            SubmitTasksResponse,
            "POST",
            workload_path(workspace, app, WorkloadKind.function, function, "tasks"),
            body=request,
        )

    def run_task(
        self,
        workspace: str,
        app: str,
        function: str,
        request: RunTaskRequest,
        *,
        wait_seconds: int | None = None,
    ) -> Generator[TaskRunEvent, None, None]:
        return self._stream_ndjson(
            TaskRunEvent,
            "POST",
            workload_path(workspace, app, WorkloadKind.function, function, "run"),
            params={"wait_seconds": wait_seconds} if wait_seconds is not None else {},
            body=request,
            follow=True,
        )

    def get_task(self, workspace: str, task_id: UUID, *, wait_seconds: int = 0) -> Task:
        return self._send(
            Task,
            "GET",
            workspace_path(workspace, "tasks", str(task_id)),
            params={"wait_seconds": wait_seconds} if wait_seconds else None,
            read_timeout=wait_seconds + _WAIT_READ_MARGIN_SECONDS if wait_seconds else None,
        )

    def get_task_result(self, workspace: str, task_id: UUID) -> Payload:
        return self._send(
            Payload,
            "GET",
            workspace_path(workspace, "tasks", str(task_id), "result"),
        )

    def wait_tasks(
        self, workspace: str, task_ids: Sequence[UUID], *, wait_seconds: int = 0
    ) -> WaitTasksResponse:
        return self._send(
            WaitTasksResponse,
            "POST",
            workspace_path(workspace, "tasks", "wait"),
            body=WaitTasksRequest(task_ids=list(task_ids), wait_seconds=wait_seconds),
            read_timeout=wait_seconds + _WAIT_READ_MARGIN_SECONDS if wait_seconds else None,
        )

    def cancel_task(self, workspace: str, task_id: UUID) -> Task:
        return self._send(
            Task,
            "POST",
            workspace_path(workspace, "tasks", str(task_id), "cancel"),
        )

    def list_tasks(
        self,
        workspace: str,
        *,
        app: str | None = None,
        function: str | None = None,
        status: TaskStatus | None = None,
        limit: int = 100,
        cursor: str | None = None,
    ) -> TaskPage:
        params = _query(
            app=app,
            function=function,
            status=status.value if status is not None else None,
            limit=limit,
            cursor=cursor,
        )
        return self._send(TaskPage, "GET", workspace_path(workspace, "tasks"), params=params)

    def stop_tasks(self, workspace: str, task_ids: Sequence[UUID]) -> StopTasksResponse:
        return self._send(
            StopTasksResponse,
            "POST",
            workspace_path(workspace, "tasks", "stop"),
            body=StopTasksRequest(task_ids=list(task_ids)),
        )

    def rerun_task(self, workspace: str, task_id: UUID) -> Task:
        return self._send(Task, "POST", workspace_path(workspace, "tasks", str(task_id), "rerun"))

    def list_apps(
        self,
        workspace: str,
        *,
        state: LiveAppState | None = None,
        limit: int = 100,
        cursor: str | None = None,
    ) -> AppPage:
        params = _query(
            state=state.value if state is not None else None, limit=limit, cursor=cursor
        )
        return self._send(AppPage, "GET", workspace_path(workspace, "apps"), params=params)

    def get_app(self, workspace: str, app: str) -> App:
        return self._send(App, "GET", workspace_path(workspace, "apps", app))

    def update_app(self, workspace: str, app: str, *, paused: bool) -> App:
        return self._send(
            App,
            "PATCH",
            workspace_path(workspace, "apps", app),
            body=AppUpdate(paused=paused),
        )

    def delete_app(self, workspace: str, app: str) -> App:
        return self._send(App, "DELETE", workspace_path(workspace, "apps", app))

    def plan_deployment(
        self, workspace: str, app: str, request: DeploymentPlanRequest
    ) -> DeploymentPlan:
        return self._send(
            DeploymentPlan,
            "POST",
            workspace_path(workspace, "apps", app, "deployment-plan"),
            body=request,
        )

    def prepare_release(self, workspace: str, app: str, spec: WorkloadSpec) -> Release:
        return self._send(
            Release,
            "POST",
            workspace_path(workspace, "apps", app, "releases"),
            body=spec,
        )

    def list_workloads(
        self,
        workspace: str,
        *,
        app: str | None = None,
        kind: WorkloadKind | None = None,
        name: str | None = None,
        workload_id: UUID | None = None,
        limit: int = 100,
        cursor: str | None = None,
    ) -> WorkloadPage:
        params = _query(
            app=app,
            kind=kind.value if kind is not None else None,
            name=name,
            id=str(workload_id) if workload_id is not None else None,
            limit=limit,
            cursor=cursor,
        )
        return self._send(
            WorkloadPage, "GET", workspace_path(workspace, "workloads"), params=params
        )

    def get_workload(
        self, workspace: str, app: str, kind: WorkloadKind, name: str, *, version: int | None = None
    ) -> WorkloadDetail:
        return self._send(
            WorkloadDetail,
            "GET",
            workload_path(workspace, app, kind, name),
            params=_query(version=version),
        )

    def stop_workload(self, workspace: str, app: str, kind: WorkloadKind, name: str) -> Workload:
        return self._send(Workload, "POST", workload_path(workspace, app, kind, name, "stop"))

    def start_workload(
        self, workspace: str, app: str, kind: WorkloadKind, name: str, *, version: int | None = None
    ) -> Workload:
        return self._send(
            Workload,
            "POST",
            workload_path(workspace, app, kind, name, "start"),
            body=StartWorkloadRequest(version=version) if version is not None else None,
        )

    def scale_workload(
        self, workspace: str, app: str, kind: WorkloadKind, name: str, containers: int
    ) -> Workload:
        return self._send(
            Workload,
            "POST",
            workload_path(workspace, app, kind, name, "scale"),
            body=ScaleRequest(containers=containers),
        )

    def delete_workload(self, workspace: str, app: str, kind: WorkloadKind, name: str) -> Workload:
        return self._send(Workload, "DELETE", workload_path(workspace, app, kind, name))

    def list_containers(
        self,
        workspace: str,
        *,
        live: bool = False,
        app: str | None = None,
        limit: int = 100,
        cursor: str | None = None,
    ) -> ContainerPage:
        params = _query(live="true" if live else None, app=app, limit=limit, cursor=cursor)
        return self._send(
            ContainerPage, "GET", workspace_path(workspace, "containers"), params=params
        )

    def get_container(self, workspace: str, container_id: UUID) -> Container:
        return self._send(
            Container,
            "GET",
            workspace_path(workspace, "containers", str(container_id)),
        )

    def stop_container(self, workspace: str, container_id: UUID) -> Container:
        return self._send(
            Container,
            "POST",
            workspace_path(workspace, "containers", str(container_id), "stop"),
        )

    def stream_task_logs(
        self,
        workspace: str,
        task_id: UUID,
        *,
        after: int = 0,
        tail: int | None = None,
        follow: bool = False,
    ) -> Iterator[LogEntry]:
        return self._stream_logs(
            workspace_path(workspace, "tasks", str(task_id), "logs"),
            after=after,
            tail=tail,
            follow=follow,
        )

    def stream_workload_logs(
        self,
        workspace: str,
        app: str,
        kind: WorkloadKind,
        name: str,
        *,
        after: int = 0,
        tail: int | None = None,
        follow: bool = False,
    ) -> Iterator[LogEntry]:
        return self._stream_logs(
            workload_path(workspace, app, kind, name, "logs"),
            after=after,
            tail=tail,
            follow=follow,
        )

    def stream_container_logs(
        self,
        workspace: str,
        container_id: UUID,
        *,
        after: int = 0,
        tail: int | None = None,
        follow: bool = False,
    ) -> Iterator[LogEntry]:
        return self._stream_logs(
            workspace_path(workspace, "containers", str(container_id), "logs"),
            after=after,
            tail=tail,
            follow=follow,
        )

    def stream_workload_output(
        self,
        workspace: str,
        app: str,
        kind: WorkloadKind,
        name: str,
        *,
        after: int = 0,
        tail: int | None = None,
        follow: bool = False,
    ) -> Iterator[ContainerLogEntry]:
        return self._stream_lines(
            ContainerLogEntry,
            workload_path(workspace, app, kind, name, "output"),
            after=after,
            tail=tail,
            follow=follow,
        )

    def stream_container_output(
        self,
        workspace: str,
        container_id: UUID,
        *,
        after: int = 0,
        tail: int | None = None,
        follow: bool = False,
    ) -> Iterator[ContainerLogEntry]:
        return self._stream_lines(
            ContainerLogEntry,
            workspace_path(workspace, "containers", str(container_id), "output"),
            after=after,
            tail=tail,
            follow=follow,
        )

    def resolve_image(self, workspace: str, definition: ImageDefinition) -> ImageResolution:
        return self._send(
            ImageResolution,
            "POST",
            workspace_path(workspace, "images", "resolve"),
            body=definition,
        )

    def build_image(
        self, workspace: str, definition: ImageDefinition, *, force: bool = False
    ) -> ImageResolution:
        return self._send(
            ImageResolution,
            "POST",
            workspace_path(workspace, "images"),
            body=definition,
            params={"force": "true"} if force else None,
        )

    def prepare_image(self, workspace: str, image_id: str) -> ImageResolution:
        return self._send(
            ImageResolution,
            "POST",
            workspace_path(workspace, "images", image_id, "prepare"),
        )

    def get_image(self, workspace: str, image_id: str) -> Image:
        return self._send(Image, "GET", workspace_path(workspace, "images", image_id))

    def list_images(self, workspace: str, *, cursor: str | None = None) -> ImagePage:
        return self._send(
            ImagePage, "GET", workspace_path(workspace, "images"), params=_query(cursor=cursor)
        )

    def delete_image(self, workspace: str, image_id: str) -> None:
        self._send(None, "DELETE", workspace_path(workspace, "images", image_id))

    def get_image_build(
        self, workspace: str, build_id: UUID, *, wait_seconds: int = 0
    ) -> ImageBuild:
        return self._send(
            ImageBuild,
            "GET",
            workspace_path(workspace, "image-builds", str(build_id)),
            params={"wait_seconds": wait_seconds} if wait_seconds else None,
            read_timeout=wait_seconds + _WAIT_READ_MARGIN_SECONDS if wait_seconds else None,
        )

    def stream_image_build_logs(
        self,
        workspace: str,
        build_id: UUID,
        *,
        after: int = 0,
        follow: bool = False,
    ) -> Iterator[ImageBuildLogEntry]:
        path = workspace_path(workspace, "image-builds", str(build_id), "logs")
        return self._stream_lines(ImageBuildLogEntry, path, after=after, tail=None, follow=follow)

    def _stream_logs(
        self, path: str, *, after: int, tail: int | None, follow: bool
    ) -> Iterator[LogEntry]:
        return self._stream_lines(LogEntry, path, after=after, tail=tail, follow=follow)

    def _stream_lines(
        self, model: type[ModelT], path: str, *, after: int, tail: int | None, follow: bool
    ) -> Iterator[ModelT]:
        params: dict[str, str | int] = {"after": after}
        if tail is not None:
            params["tail"] = tail
        if follow:
            params["follow"] = "true"
        return self._stream_ndjson(model, "GET", path, params=params, follow=follow)

    def _stream_ndjson(
        self,
        model: type[ModelT],
        method: str,
        path: str,
        *,
        params: Mapping[str, str | int],
        body: BaseModel | None = None,
        follow: bool,
    ) -> Generator[ModelT, None, None]:
        read = self.timeout_seconds
        if follow:
            read = max(read, _LOG_HEARTBEAT_WINDOW_SECONDS)
        timeout = httpx.Timeout(self.timeout_seconds, read=read)
        content = (
            body.model_dump_json(exclude_unset=True, by_alias=True).encode()
            if body is not None
            else None
        )
        headers = {"Content-Type": "application/json"} if content is not None else None
        try:
            with self._client().stream(
                method, path, params=params, content=content, headers=headers, timeout=timeout
            ) as response:
                report_client_version(response.headers.get(RECOMMENDED_CLIENT_VERSION_HEADER))
                if response.status_code >= 300:
                    response.read()
                    raise _api_error(response)
                for line in response.iter_lines():
                    if not line.strip():
                        continue
                    try:
                        yield model.model_validate_json(line)
                    except ValidationError as exc:
                        raise ApiError(
                            status_code=response.status_code,
                            code=None,
                            message=f"invalid {model.__name__} from {path}: {exc}",
                        ) from exc
        except httpx.HTTPError as exc:
            raise ApiConnectionError(method, path, str(exc) or type(exc).__name__) from exc

    def list_secrets(
        self, workspace: str, *, cursor: str | None = None, limit: int | None = None
    ) -> SecretPage:
        return self._send(
            SecretPage,
            "GET",
            workspace_path(workspace, "secrets"),
            params=_query(cursor=cursor, limit=limit),
        )

    def get_secret(self, workspace: str, name: str) -> Secret:
        return self._send(Secret, "GET", workspace_path(workspace, "secrets", name))

    def set_secret(
        self, workspace: str, name: str, value: str, *, exists: bool | None = None
    ) -> Secret:
        headers = {} if exists is None else {"If-Match" if exists else "If-None-Match": "*"}
        return self._send(
            Secret,
            "PUT",
            workspace_path(workspace, "secrets", name),
            body=SecretValueUpdate(value=value),
            headers=headers,
        )

    def delete_secret(self, workspace: str, name: str) -> None:
        self._send(None, "DELETE", workspace_path(workspace, "secrets", name))

    def get_secret_value(self, workspace: str, name: str) -> SecretValue:
        return self._send(SecretValue, "GET", workspace_path(workspace, "secrets", name, "value"))

    def list_webhooks(
        self, workspace: str, *, cursor: str | None = None, limit: int | None = None
    ) -> WebhookPage:
        return self._send(
            WebhookPage,
            "GET",
            workspace_path(workspace, "webhooks"),
            params=_query(cursor=cursor, limit=limit),
        )

    def create_webhook(
        self,
        workspace: str,
        url: str,
        events: Sequence[WebhookEvent],
        *,
        apps: Sequence[str] | None = None,
        description: str | None = None,
        enabled: bool | None = None,
    ) -> Webhook:
        fields: dict[str, object] = {"url": url, "events": list(events)}
        if apps is not None:
            fields["apps"] = list(apps)
        if description is not None:
            fields["description"] = description
        if enabled is not None:
            fields["enabled"] = enabled
        return self._send(
            Webhook,
            "POST",
            workspace_path(workspace, "webhooks"),
            body=WebhookCreate.model_validate(fields),
        )

    def update_webhook(
        self,
        workspace: str,
        webhook: UUID,
        *,
        url: str | None = None,
        apps: Sequence[str] | None = None,
        events: Sequence[WebhookEvent] | None = None,
        description: str | None = None,
        enabled: bool | None = None,
    ) -> Webhook:
        fields: dict[str, object] = {}
        if url is not None:
            fields["url"] = url
        if apps is not None:
            fields["apps"] = list(apps)
        if events is not None:
            fields["events"] = list(events)
        if description is not None:
            fields["description"] = description
        if enabled is not None:
            fields["enabled"] = enabled
        return self._send(
            Webhook,
            "PATCH",
            workspace_path(workspace, "webhooks", str(webhook)),
            body=WebhookUpdate.model_validate(fields),
        )

    def delete_webhook(self, workspace: str, webhook: UUID) -> None:
        self._send(None, "DELETE", workspace_path(workspace, "webhooks", str(webhook)))

    def test_webhook(self, workspace: str, webhook: UUID) -> WebhookDelivery:
        return self._send(
            WebhookDelivery,
            "POST",
            workspace_path(workspace, "webhooks", str(webhook), "test"),
        )

    def list_webhook_deliveries(
        self,
        workspace: str,
        webhook: UUID,
        *,
        cursor: str | None = None,
        limit: int | None = None,
    ) -> WebhookDeliveryPage:
        return self._send(
            WebhookDeliveryPage,
            "GET",
            workspace_path(workspace, "webhooks", str(webhook), "deliveries"),
            params=_query(cursor=cursor, limit=limit),
        )

    def _client(self) -> httpx.Client:
        if self._http is None:
            headers = {"User-Agent": f"lazycloud/{client_version()}"}
            if self.container_api:
                self._http = httpx.Client(
                    base_url=_CONTAINER_BASE_URL,
                    headers=headers,
                    transport=httpx.HTTPTransport(uds=self.container_api),
                    timeout=self.timeout_seconds,
                    event_hooks={"request": [_name_calling_task]},
                )
                return self._http
            if self.token:
                headers["Authorization"] = f"Bearer {self.token}"
            self._http = httpx.Client(
                base_url=self.endpoint.rstrip("/"),
                headers=headers,
                timeout=self.timeout_seconds,
            )
        return self._http

    @overload
    def _send(
        self,
        model: type[ModelT],
        method: str,
        path: str,
        *,
        body: BaseModel | None = None,
        params: Mapping[str, str | int] | None = None,
        headers: Mapping[str, str] | None = None,
        read_timeout: float | None = None,
    ) -> ModelT: ...

    @overload
    def _send(
        self,
        model: None,
        method: str,
        path: str,
        *,
        body: BaseModel | None = None,
        params: Mapping[str, str | int] | None = None,
        headers: Mapping[str, str] | None = None,
        read_timeout: float | None = None,
    ) -> None: ...

    def _send(
        self,
        model: type[ModelT] | None,
        method: str,
        path: str,
        *,
        body: BaseModel | None = None,
        params: Mapping[str, str | int] | None = None,
        headers: Mapping[str, str] | None = None,
        read_timeout: float | None = None,
    ) -> ModelT | None:
        content = (
            body.model_dump_json(exclude_unset=True, by_alias=True).encode()
            if body is not None
            else None
        )
        timeout = (
            httpx.Timeout(self.timeout_seconds, read=read_timeout)
            if read_timeout is not None
            else None
        )
        try:
            response = self._client().request(
                method,
                path,
                content=content,
                params=params,
                headers={
                    **(headers or {}),
                    **({"Content-Type": "application/json"} if content is not None else {}),
                },
                timeout=timeout if timeout is not None else httpx.USE_CLIENT_DEFAULT,
            )
        except httpx.HTTPError as exc:
            raise ApiConnectionError(method, path, str(exc) or type(exc).__name__) from exc
        report_client_version(response.headers.get(RECOMMENDED_CLIENT_VERSION_HEADER))
        if response.status_code >= 300:
            raise _api_error(response)
        if model is None:
            return None
        try:
            return model.model_validate_json(response.content)
        except ValidationError as exc:
            raise ApiError(
                status_code=response.status_code,
                code=None,
                message=f"{method} {path} returned an invalid {model.__name__}: {exc}",
            ) from exc


def _name_calling_task(request: httpx.Request) -> None:
    task_id = current_task_id()
    if task_id:
        request.headers[TASK_HEADER] = task_id


def is_transient(error: Exception) -> bool:
    if isinstance(error, ApiConnectionError):
        return True
    return isinstance(error, ApiError) and error.status_code in {502, 503, 504}


def retry(
    call: Callable[[], T],
    *,
    transient: Callable[[Exception], bool] = is_transient,
    attempts: int | None = None,
    seconds: float | None = None,
) -> T:
    """Call until it succeeds, a failure is not transient, or the attempts or seconds run out."""
    failures = 0
    failing_since = 0.0
    while True:
        try:
            return call()
        except Exception as exc:
            failures += 1
            if failures == 1:
                failing_since = time.monotonic()
            if (
                not transient(exc)
                or failures == attempts
                or (seconds is not None and time.monotonic() - failing_since >= seconds)
            ):
                raise
        time.sleep(min(settings().retry_delay_seconds * 2 ** (failures - 1), 8.0))


def _api_error(response: httpx.Response) -> ApiError:
    try:
        error = Error.model_validate_json(response.content)
    except ValidationError:
        text = response.text.strip()[:500] or response.reason_phrase
        return ApiError(
            status_code=response.status_code,
            code=None,
            message=text,
            url=str(response.request.url),
        )
    return ApiError(
        status_code=response.status_code,
        code=error.code,
        message=error.message,
        refusals=error.refusals,
    )


def _query(**values: str | int | None) -> dict[str, str | int]:
    return {name: value for name, value in values.items() if value not in (None, "")}


def _path(*segments: str) -> str:
    return "/" + "/".join(quote(segment, safe="") for segment in segments)


def workspace_path(workspace: str, *segments: str) -> str:
    return _path("v1", "workspaces", workspace, *segments)


def workload_path(workspace: str, app: str, kind: WorkloadKind, name: str, *segments: str) -> str:
    return workspace_path(workspace, "apps", app, "workloads", kind.value, name, *segments)


__all__ = [
    "ApiClient",
    "ApiConnectionError",
    "ApiError",
    "is_transient",
    "pages",
    "retry",
]
