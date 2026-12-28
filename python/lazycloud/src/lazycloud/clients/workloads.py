from __future__ import annotations

import time
from collections.abc import Mapping
from dataclasses import dataclass

import httpx

from lazycloud.aio import check_caller
from lazycloud.clients.api import (
    ApiClient,
    _api_error,
    _query,
    workload_path,
    workspace_path,
)
from lazycloud.contracts.api import (
    ContainerFile,
    ContainerFileList,
    ContainerPort,
    ContainerPortList,
    CreateInstanceRequest,
    Devbox,
    ErrorCode,
    ExposePortRequest,
    FileMatches,
    FilesystemImage,
    FindInFilesRequest,
    Instance,
    KeepWarm,
    KeepWarmRequest,
    KillRequest,
    MemorySnapshot,
    NetworkPolicy,
    PodRole,
    Process,
    ProcessList,
    ProcessRequest,
    ReplacedFiles,
    ReplaceInFilesRequest,
    SandboxPage,
    SandboxStats,
    SshCertificate,
    SshCertificateRequest,
    SshHostPage,
    WorkloadKind,
)
from lazycloud.control import valid_request
from lazycloud.exceptions import ApiConnectionError, ApiError, SdkError

_FILE_TRANSFER_TIMEOUT = 600.0
TRUNCATED_HEADER = "Lazycloud-Truncated"
CONTAINER_WAIT_SECONDS = 5.0
_READY_POLL_SECONDS = 0.5
_MAX_FILE_MIB = 64


@dataclass(frozen=True, slots=True)
class FileContent:
    data: bytes
    truncated: bool


@dataclass
class WorkloadsClient:
    api: ApiClient
    workspace: str

    def create_instance(self, request: CreateInstanceRequest) -> Instance:
        return self.api._send(
            Instance, "POST", workspace_path(self.workspace, "instances"), body=request
        )

    def connect(self, container_id: str, *, wait_seconds: int = 0) -> Instance:
        return self.api._held(
            Instance,
            "POST",
            self._container(container_id, "connect"),
            wait_seconds=wait_seconds,
        )

    def wait_until_ready(self, container_id: str, *, timeout_seconds: float) -> Instance:
        deadline = time.monotonic() + timeout_seconds
        while True:
            check_caller()
            asked = time.monotonic()
            hold = min(CONTAINER_WAIT_SECONDS, deadline - asked)
            try:
                return self.connect(container_id, wait_seconds=max(0, int(hold)))
            except ApiError as exc:
                if exc.code is ErrorCode.conflict:
                    reason = self._exit_message(container_id)
                    problem = f"{exc.message}: {reason}" if reason else exc.message
                    raise SdkError(f"container {container_id} stopped: {problem}") from exc
                if exc.code is not ErrorCode.unavailable:
                    raise
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    raise TimeoutError(
                        f"container {container_id} was still starting after "
                        f"{timeout_seconds:g} seconds: {exc.message}"
                    ) from exc
            if time.monotonic() - asked < hold:
                time.sleep(min(_READY_POLL_SECONDS, remaining))

    def _exit_message(self, container_id: str) -> str | None:
        try:
            return self.api.get_container(self.workspace, container_id).exit_message
        except SdkError:
            return None

    def start_process(self, container_id: str, request: ProcessRequest) -> Process:
        return self.api._send(
            Process, "POST", self._container(container_id, "processes"), body=request
        )

    def get_process(
        self, container_id: str, process_id: str, *, wait_seconds: float = 0
    ) -> Process:
        return self.api._held(
            Process,
            "GET",
            self._container(container_id, "processes", process_id),
            wait_seconds=wait_seconds,
        )

    def kill_process(self, container_id: str, process_id: str) -> None:
        self.api._send(
            None,
            "POST",
            self._container(container_id, "processes", process_id, "kill"),
            body=KillRequest(),
        )

    def list_processes(self, container_id: str) -> ProcessList:
        return self.api._send(ProcessList, "GET", self._container(container_id, "processes"))

    def list_files(self, container_id: str, path: str) -> ContainerFileList:
        return self.api._send(
            ContainerFileList,
            "GET",
            self._container(container_id, "files"),
            params={"path": path},
        )

    def stat_file(self, container_id: str, path: str) -> ContainerFile:
        return self.api._send(
            ContainerFile,
            "GET",
            self._container(container_id, "files", "stat"),
            params={"path": path},
        )

    def delete_file(self, container_id: str, path: str) -> None:
        self.api._send(
            None, "DELETE", self._container(container_id, "files"), params={"path": path}
        )

    def download_file(self, container_id: str, path: str) -> FileContent:
        try:
            response = self._raw(
                "GET", self._container(container_id, "files", "content"), params={"path": path}
            )
        except ApiError as exc:
            if exc.code is ErrorCode.payload_too_large:
                raise _too_large(f"{path} is") from exc
            raise
        return FileContent(
            data=response.content,
            truncated=response.headers.get(TRUNCATED_HEADER, "").lower() == "true",
        )

    def upload_file(
        self, container_id: str, path: str, content: bytes, *, mode: int = 0o644
    ) -> None:
        refuse_large_file(path, len(content))
        self._raw(
            "PUT",
            self._container(container_id, "files", "content"),
            params={"path": path, "mode": mode},
            content=content,
        )

    def find_in_files(self, container_id: str, request: FindInFilesRequest) -> FileMatches:
        return self.api._send(
            FileMatches, "POST", self._container(container_id, "files", "find"), body=request
        )

    def replace_in_files(self, container_id: str, request: ReplaceInFilesRequest) -> ReplacedFiles:
        return self.api._send(
            ReplacedFiles,
            "POST",
            self._container(container_id, "files", "replace"),
            body=request,
        )

    def create_directory(self, container_id: str, path: str, *, mode: int = 0o755) -> None:
        self.api._send(
            None,
            "POST",
            self._container(container_id, "directories"),
            params={"path": path, "mode": mode},
        )

    def delete_directory(self, container_id: str, path: str) -> None:
        self.api._send(
            None, "DELETE", self._container(container_id, "directories"), params={"path": path}
        )

    def expose_port(self, container_id: str, port: int) -> ContainerPort:
        return self.api._send(
            ContainerPort,
            "POST",
            self._container(container_id, "ports"),
            body=valid_request(ExposePortRequest, port=port),
        )

    def list_ports(self, container_id: str) -> ContainerPortList:
        return self.api._send(ContainerPortList, "GET", self._container(container_id, "ports"))

    def network(self, container_id: str) -> NetworkPolicy:
        return self.api._send(NetworkPolicy, "GET", self._container(container_id, "network"))

    def set_network(self, container_id: str, policy: NetworkPolicy) -> NetworkPolicy:
        return self.api._send(
            NetworkPolicy, "PUT", self._container(container_id, "network"), body=policy
        )

    def set_keep_warm(self, container_id: str, keep_warm: int) -> KeepWarm:
        return self.api._send(
            KeepWarm,
            "PUT",
            self._container(container_id, "keep-warm"),
            body=valid_request(KeepWarmRequest, keep_warm_seconds=keep_warm),
        )

    def snapshot(self, container_id: str) -> MemorySnapshot:
        return self.api._send(
            MemorySnapshot,
            "POST",
            self._container(container_id, "snapshots"),
        )

    def get_snapshot(self, snapshot_id: str, *, wait_seconds: int) -> MemorySnapshot:
        return self.api._held(
            MemorySnapshot,
            "GET",
            workspace_path(self.workspace, "memory-snapshots", snapshot_id),
            wait_seconds=wait_seconds,
        )

    def delete_snapshot(self, snapshot_id: str) -> None:
        self.api._send(
            None, "DELETE", workspace_path(self.workspace, "memory-snapshots", snapshot_id)
        )

    def create_filesystem_image(self, container_id: str) -> FilesystemImage:
        return self.api._send(
            FilesystemImage,
            "POST",
            self._container(container_id, "filesystem-images"),
        )

    def get_filesystem_image(self, publish_id: str, *, wait_seconds: int) -> FilesystemImage:
        return self.api._held(
            FilesystemImage,
            "GET",
            workspace_path(self.workspace, "filesystem-images", publish_id),
            wait_seconds=wait_seconds,
        )

    def list_sandboxes(self, *, app: str | None = None, cursor: str | None = None) -> SandboxPage:
        return self.api._send(
            SandboxPage,
            "GET",
            workspace_path(self.workspace, "sandboxes"),
            params=_query(app=app, limit=100, cursor=cursor),
        )

    def sandbox_stats(self, *, app: str | None = None) -> SandboxStats:
        return self.api._send(
            SandboxStats,
            "GET",
            workspace_path(self.workspace, "sandboxes", "stats"),
            params=_query(app=app),
        )

    def devbox(self, app: str, name: str) -> Devbox:
        path = workload_path(self.workspace, app, WorkloadKind.pod, name, "devbox")
        return self.api._send(Devbox, "GET", path)

    def start_devbox(self, app: str, name: str) -> Devbox:
        path = workload_path(self.workspace, app, WorkloadKind.pod, name, "devbox", "start")
        return self.api._send(Devbox, "POST", path)

    def stop_devbox(self, app: str, name: str) -> Devbox:
        path = workload_path(self.workspace, app, WorkloadKind.pod, name, "devbox", "stop")
        return self.api._send(Devbox, "POST", path)

    def create_ssh_certificate(self, public_key: str) -> SshCertificate:
        return self.api._send(
            SshCertificate,
            "POST",
            workspace_path(self.workspace, "ssh", "certificates"),
            body=SshCertificateRequest(public_key=public_key),
        )

    def ssh_hosts(
        self,
        *,
        app: str | None = None,
        pod: str | None = None,
        role: PodRole | None = None,
        limit: int = 100,
        cursor: str | None = None,
    ) -> SshHostPage:
        return self.api._send(
            SshHostPage,
            "GET",
            workspace_path(self.workspace, "ssh", "hosts"),
            params=_query(
                app=app,
                pod=pod,
                role=role.value if role is not None else None,
                limit=limit,
                cursor=cursor or None,
            ),
        )

    def shell_url(self, container_id: str, *, cols: int, rows: int, term: str) -> str:
        query = httpx.QueryParams({"cols": cols, "rows": rows, "term": term})
        return websocket_url(self.api.endpoint, f"{self._container(container_id, 'shell')}?{query}")

    def ssh_tunnel_url(self, app: str, pod: str) -> str:
        return websocket_url(
            self.api.endpoint, workload_path(self.workspace, app, WorkloadKind.pod, pod, "ssh")
        )

    def _raw(
        self,
        method: str,
        path: str,
        *,
        params: Mapping[str, str | int],
        content: bytes | None = None,
    ) -> httpx.Response:
        try:
            response = self.api._client().request(
                method,
                path,
                params=params,
                content=content,
                headers=(
                    {"Content-Type": "application/octet-stream"} if content is not None else None
                ),
                timeout=httpx.Timeout(self.api.timeout_seconds, read=_FILE_TRANSFER_TIMEOUT),
            )
        except httpx.HTTPError as exc:
            raise ApiConnectionError(method, path, str(exc) or type(exc).__name__) from exc
        if response.status_code >= 300:
            raise _api_error(response)
        return response

    def _container(self, container_id: str, *segments: str) -> str:
        return workspace_path(self.workspace, "containers", container_id, *segments)


def refuse_large_file(path: str, size: int) -> None:
    if size > _MAX_FILE_MIB << 20:
        raise _too_large(f"{path} is {size} bytes,")


def _too_large(measured: str) -> ApiError:
    return ApiError(
        status_code=413,
        code=ErrorCode.payload_too_large,
        message=f"{measured} more than the {_MAX_FILE_MIB} MiB a sandbox file can have; "
        "put a larger one in a volume",
    )


def websocket_url(endpoint: str, path: str) -> str:
    base = httpx.URL(endpoint.rstrip("/"))
    schemes = {"http": "ws", "https": "wss"}
    if base.scheme not in schemes:
        msg = f"unsupported API endpoint scheme: {base.scheme or '<missing>'}"
        raise ValueError(msg)
    return f"{schemes[base.scheme]}://{base.netloc.decode()}{base.path.rstrip('/')}{path}"


__all__ = [
    "CONTAINER_WAIT_SECONDS",
    "FileContent",
    "WorkloadsClient",
    "refuse_large_file",
    "websocket_url",
]
