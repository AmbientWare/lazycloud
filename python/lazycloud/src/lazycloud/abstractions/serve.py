from __future__ import annotations

import hashlib
import json
import time
from collections.abc import Collection, Mapping
from dataclasses import dataclass
from pathlib import Path
from uuid import UUID

import httpx

from lazycloud._shared.deployments import DeploymentKind
from lazycloud._shared.image_building.authoring import LinuxArchitecture
from lazycloud._shared.paths import state_home
from lazycloud.abstractions.http_calls import request_method
from lazycloud.abstractions.workspace_sync import (
    DirectorySync,
    FilesChangedError,
    FileState,
    snapshot_files,
    snapshot_inputs,
)
from lazycloud.clients.api import ApiClient, ApiConnectionError, ApiError
from lazycloud.clients.endpoints import (
    PREVIEW_WAIT_SECONDS,
    create_preview,
    get_preview,
    stop_preview,
    stream_preview_output,
    sync_preview_files,
)
from lazycloud.contracts.api import (
    ErrorCode,
    HttpKind,
    HttpSpec,
    Preview,
    PreviewRequest,
    PreviewState,
)
from lazycloud.control import api_client, require_workspace, resolve_control_client_config
from lazycloud.exceptions import ProgramError, SdkError
from lazycloud.programs import WorkloadDefinition, WorkloadSource
from lazycloud.session.interrupts import uninterrupted
from lazycloud.source_sync import source_archive
from lazycloud.terminal import Terminal

DEFAULT_PREVIEW_RECORD_TTL_SECONDS = 24 * 60 * 60
SYNC_WAIT_SECONDS = 5


class ServeError(SdkError):
    pass


@dataclass(frozen=True, slots=True)
class ServePreviewRecord:
    kind: str
    name: str
    app: str
    workspace: str
    endpoint: str
    preview_id: str
    container_id: str
    url: str
    created_at: float
    expires_at: float

    def payload(self) -> dict[str, object]:
        return {
            "kind": self.kind,
            "name": self.name,
            "app": self.app,
            "workspace": self.workspace,
            "endpoint": self.endpoint,
            "preview_id": self.preview_id,
            "container_id": self.container_id,
            "url": self.url,
            "created_at": self.created_at,
            "expires_at": self.expires_at,
        }

    @classmethod
    def from_payload(cls, payload: Mapping[str, object]) -> ServePreviewRecord:
        return cls(
            kind=str(payload["kind"]),
            name=str(payload["name"]),
            app=str(payload["app"]),
            workspace=str(payload["workspace"]),
            endpoint=str(payload["endpoint"]),
            preview_id=str(payload["preview_id"]),
            container_id=str(payload["container_id"]),
            url=str(payload["url"]),
            created_at=float(str(payload["created_at"])),
            expires_at=float(str(payload["expires_at"])),
        )


def _preview_record_path(*, kind: str, name: str, app: str, workspace: str, endpoint: str) -> Path:
    key = "\n".join((endpoint.rstrip("/"), workspace, app, kind, name))
    return state_home() / "serve-previews" / f"{hashlib.sha256(key.encode()).hexdigest()}.json"


def write_serve_preview(
    *,
    kind: str,
    name: str,
    app: str,
    workspace: str,
    endpoint: str,
    preview_id: str,
    container_id: str,
    url: str,
    ttl_seconds: float = DEFAULT_PREVIEW_RECORD_TTL_SECONDS,
) -> ServePreviewRecord:
    now = time.time()
    record = ServePreviewRecord(
        kind=kind,
        name=name,
        app=app,
        workspace=workspace,
        endpoint=endpoint,
        preview_id=preview_id,
        container_id=container_id,
        url=url,
        created_at=now,
        expires_at=now + ttl_seconds,
    )
    path = _preview_record_path(
        kind=kind, name=name, app=app, workspace=workspace, endpoint=endpoint
    )
    path.parent.mkdir(parents=True, exist_ok=True)
    temp = path.with_suffix(".tmp")
    temp.write_text(json.dumps(record.payload(), sort_keys=True), encoding="utf-8")
    temp.replace(path)
    return record


def read_serve_preview(
    *,
    kind: str,
    name: str,
    app: str,
    workspace: str,
    client: ApiClient,
) -> ServePreviewRecord | None:
    """The preview `serve` runs from this machine, if one still does.

    A preview whose state cannot be read raises: a call must not run another release instead.
    """
    path = _preview_record_path(
        kind=kind, name=name, app=app, workspace=workspace, endpoint=client.endpoint
    )
    try:
        record = ServePreviewRecord.from_payload(json.loads(path.read_text(encoding="utf-8")))
    except (FileNotFoundError, KeyError, TypeError, ValueError):
        record = None
    if record is not None and record.expires_at > time.time():
        try:
            preview = get_preview(client, workspace, UUID(record.preview_id))
        except ApiError as exc:
            if exc.code is not ErrorCode.not_found:
                raise
        else:
            if not _ended(preview):
                return record
    path.unlink(missing_ok=True)
    return None


def _ended(preview: Preview) -> bool:
    """A preview that stopped on a failure before it expires starts again on new changes."""
    return preview.state is PreviewState.stopped and preview.expires_at is None


def remove_serve_preview(record: ServePreviewRecord) -> None:
    _preview_record_path(
        kind=record.kind,
        name=record.name,
        app=record.app,
        workspace=record.workspace,
        endpoint=record.endpoint,
    ).unlink(missing_ok=True)


def print_invocation_details(
    terminal: Terminal,
    *,
    url: str,
    http: HttpSpec | None,
    authorized: bool,
    token_configured: bool,
) -> None:
    method = _curl_method(http)
    command = [f"curl -X {method} '{url}'", "-H 'Accept: */*'"]
    if authorized:
        token = "[YOUR_AUTH_TOKEN]" if token_configured else "[TOKEN]"
        command.append(f"-H 'Authorization: Bearer {token}'")
    if method in _METHODS_WITH_A_BODY:
        command += ["-H 'Content-Type: application/json'", "-d '{}'"]
    terminal.header("Preview URL")
    terminal.line("")
    for part in command[:-1]:
        terminal.line(f"{part} \\")
    terminal.line(command[-1])
    terminal.line("")
    terminal.header("Container output")


_METHODS_WITH_A_BODY = frozenset({"POST", "PUT", "PATCH"})


def _curl_method(http: HttpSpec | None) -> str:
    if http is None:
        return "POST"
    if http.kind is not HttpKind.endpoint:
        return "GET"
    return request_method(method.value for method in http.methods)


class WorkspaceSyncer(DirectorySync):
    def __init__(
        self,
        root: Path,
        *,
        client: ApiClient,
        workspace: str,
        preview: UUID,
        source: WorkloadSource,
        architecture: LinuxArchitecture,
        inputs: Collection[Path],
        snapshot: dict[str, FileState],
        terminal: Terminal,
    ) -> None:
        super().__init__(root, synced=snapshot, terminal=terminal)
        self._client = client
        self._workspace = workspace
        self._preview = preview
        self._source = source
        self._architecture: LinuxArchitecture = architecture
        self._inputs = inputs
        self._changes: dict[str, Path | None] = {}
        self._delivered = ""

    def start(self) -> None:
        super().start()
        count = len(self._synced)
        self.detail(f"Watching {count} file{'s' if count != 1 else ''}")

    def files(self) -> dict[str, FileState]:
        return _watched_files(self.root, self._inputs)

    def rescan(self) -> dict[str, FileState]:
        if self._source.program is not None:
            self._inputs = self._source.program.inputs(self._architecture)
            for directory in {path if path.is_dir() else path.parent for path in self._inputs}:
                if not directory.is_relative_to(self.root):
                    self.watch(directory)
        return self.files()

    def failed(self, failure: Exception) -> None:
        if self.terminal is None or not isinstance(failure, (ProgramError, ServeError)):
            super().failed(failure)
            return
        self.terminal.error(str(failure))
        if isinstance(failure, ProgramError):
            self.terminal.warn("the last program that built keeps running")

    def apply(self, changed: list[str], removed: list[str]) -> None:
        if self._source.tree:
            self._changes |= {self._path(n): self.root / n for n in changed if _in_tree(n)}
            self._changes |= {self._path(n): None for n in removed if _in_tree(n)}
        files = {name: path for name, path in self._changes.items() if path is not None}
        if self._source.program is not None:
            files |= self._source.program.build(self._architecture)
        gone = [name for name, path in self._changes.items() if path is None]
        try:
            with source_archive(dict(sorted(files.items())), removed=sorted(gone)) as archive:
                if archive.sha256 != self._delivered:
                    self._client.store_source(self._workspace, archive.sha256, archive.path)
                    self._deliver(archive.sha256)
        except FileNotFoundError as exc:
            raise FilesChangedError from exc

    def _deliver(self, changes: str) -> None:
        self._delivered = ""
        preview: Preview | None = None
        while preview is None or preview.state is PreviewState.starting:
            if self.superseded():
                raise FilesChangedError
            if preview is None:
                preview = sync_preview_files(
                    self._client,
                    self._workspace,
                    self._preview,
                    changes,
                    wait_seconds=SYNC_WAIT_SECONDS,
                )
            else:
                preview = get_preview(
                    self._client, self._workspace, self._preview, wait_seconds=SYNC_WAIT_SECONDS
                )
        if preview.state is PreviewState.stopped and not _ended(preview):
            raise ServeError(f"your last change does not run: {preview.error}")
        self._delivered = changes

    def _path(self, relative: str) -> str:
        return "/".join((*self._source.prefix, relative))


def _watched_files(root: Path, inputs: Collection[Path]) -> dict[str, FileState]:
    """The files that are synced, then what the program alone is built from, by full path."""
    files = snapshot_files(root)
    synced = {root / relative for relative in files}
    return files | {
        str(path): state for path, state in snapshot_inputs(inputs).items() if path not in synced
    }


def _in_tree(name: str) -> bool:
    return not Path(name).is_absolute()


@dataclass
class ServePreviewSession:
    client: ApiClient
    workspace: str
    preview: Preview
    terminal: Terminal
    http: HttpSpec | None
    authorized: bool
    token_configured: bool
    syncer: WorkspaceSyncer | None = None
    record: ServePreviewRecord | None = None
    reconnect_seconds: float = 0.5

    def run(self) -> None:
        print_invocation_details(
            self.terminal,
            url=self.preview.url,
            http=self.http,
            authorized=self.authorized,
            token_configured=self.token_configured,
        )
        try:
            if self.syncer is not None:
                self.syncer.start()
            self._follow()
        except KeyboardInterrupt:
            self.terminal.header("Stopping serve container")
            self._stop()
        except Exception:
            self.terminal.header("Stopping serve container")
            self._stop()
            raise
        finally:
            if self.syncer is not None:
                self.syncer.stop()
            if self.record is not None:
                remove_serve_preview(self.record)

    def _stop(self) -> None:
        if self.syncer is not None:
            self.syncer.stop(wait=False)
        try:
            # Ctrl-C can arrive twice: from the terminal and from a program that runs this.
            uninterrupted(lambda: stop_preview(self.client, self.workspace, self.preview.id))
        except SdkError as exc:
            self.terminal.warn(f"failed to stop serve container: {exc}")

    def _follow(self) -> None:
        after = 0
        reported = False
        while True:
            try:
                for entry in stream_preview_output(
                    self.client, self.workspace, self.preview.id, after=after, follow=True
                ):
                    reported = False
                    after = entry.id
                    self.terminal.write(
                        entry.data if entry.data.endswith("\n") else entry.data + "\n"
                    )
            except (ApiConnectionError, httpx.HTTPError):
                if not reported:
                    self.terminal.warn("serve attach connection lost; reconnecting")
                    reported = True
                time.sleep(self.reconnect_seconds)
                continue
            state = get_preview(self.client, self.workspace, self.preview.id)
            if _ended(state):
                if state.error:
                    self.terminal.error(state.error)
                self.terminal.warn("serve container stopped")
                return
            self.terminal.warn("serve attach stream ended; retrying")
            time.sleep(self.reconnect_seconds)


def serve_workload(
    workload: WorkloadDefinition,
    *,
    timeout: int = 0,
    sync_dir: str | None = None,
    workspace: str | None = None,
    terminal: Terminal | None = None,
) -> Preview:
    from lazycloud.session.deployment import prepare_workload

    terminal = terminal or Terminal()
    config = resolve_control_client_config(workspace=workspace, timeout_seconds=60)
    client = api_client(config)
    selected = require_workspace(config)
    root = Path(sync_dir or ".").expanduser().resolve()
    program = workload.source(root).program
    inputs = program.inputs(workload.image.architecture) if program is not None else ()
    snapshot = _watched_files(root, inputs)
    prepared = prepare_workload(
        workload, client=client, workspace=selected, source_root=root, terminal=terminal
    )
    spec = prepared.spec
    app = workload._app_slug
    with terminal.step("Preview", "starting") as step:
        preview = create_preview(
            client, selected, app, PreviewRequest(spec=spec, timeout_seconds=timeout)
        )
        try:
            while preview.state is PreviewState.starting:
                preview = get_preview(
                    client, selected, preview.id, wait_seconds=PREVIEW_WAIT_SECONDS
                )
        except BaseException:
            uninterrupted(lambda: stop_preview(client, selected, preview.id))
            raise
        if preview.state is PreviewState.stopped:
            reason = preview.stop_reason.value if preview.stop_reason else "stopped"
            step.fail(f"{reason} before it was ready")
            detail = f": {preview.error}" if preview.error else ""
            raise ServeError(
                f"the preview of {spec.name} stopped before its container was ready{detail}"
            )
        step.done("ready")
    record = write_serve_preview(
        kind=spec.http.kind.value if spec.http is not None else spec.kind.value,
        name=spec.name,
        app=app,
        workspace=selected,
        endpoint=config.endpoint,
        preview_id=str(preview.id),
        container_id=str(preview.container_id or ""),
        url=preview.url,
    )
    ServePreviewSession(
        client=client,
        workspace=selected,
        preview=preview,
        terminal=terminal,
        http=spec.http,
        authorized=workload.kind is DeploymentKind.Function or spec.authorized is not False,
        token_configured=bool(config.token),
        syncer=WorkspaceSyncer(
            root,
            client=client,
            workspace=selected,
            preview=preview.id,
            source=prepared.source,
            architecture=prepared.architecture,
            inputs=inputs,
            snapshot=snapshot,
            terminal=terminal,
        ),
        record=record,
    ).run()
    return preview


__all__ = [
    "ServeError",
    "ServePreviewRecord",
    "ServePreviewSession",
    "WorkspaceSyncer",
    "print_invocation_details",
    "read_serve_preview",
    "remove_serve_preview",
    "serve_workload",
    "write_serve_preview",
]
