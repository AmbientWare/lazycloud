from __future__ import annotations

import hashlib
import io
import json
import tarfile
import threading
import time
from collections.abc import Collection, Iterable, Mapping
from dataclasses import dataclass, field
from pathlib import Path
from uuid import UUID

import httpx
from watchdog.observers.api import BaseObserver

from lazycloud._shared.deployments import DeploymentKind
from lazycloud._shared.image_building.authoring import LinuxArchitecture
from lazycloud._shared.paths import state_home
from lazycloud.abstractions.workspace_sync import (
    DEFAULT_SYNC_DEBOUNCE_SECONDS,
    FileState,
    snapshot_files,
    snapshot_inputs,
    sync_changes,
    watch_directories,
    watch_files,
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
from lazycloud.contracts.api import HttpKind, HttpSpec, Preview, PreviewRequest, PreviewState
from lazycloud.control import api_client, require_workspace, resolve_control_client_config
from lazycloud.exceptions import ProgramError, SdkError
from lazycloud.programs import WorkloadDefinition, WorkloadSource
from lazycloud.session.interrupts import uninterrupted
from lazycloud.source_sync import source_archive
from lazycloud.terminal import Terminal

DEFAULT_PREVIEW_RECORD_TTL_SECONDS = 24 * 60 * 60
MAX_SYNC_BYTES = 32 << 20
REMOVED_RECORD = "LAZYCLOUD.removed"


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
    endpoint: str,
    client: ApiClient | None = None,
) -> ServePreviewRecord | None:
    path = _preview_record_path(
        kind=kind, name=name, app=app, workspace=workspace, endpoint=endpoint
    )
    try:
        record = ServePreviewRecord.from_payload(json.loads(path.read_text(encoding="utf-8")))
    except (FileNotFoundError, KeyError, TypeError, ValueError):
        path.unlink(missing_ok=True)
        return None
    if record.expires_at <= time.time():
        path.unlink(missing_ok=True)
        return None
    if client is not None:
        try:
            preview = get_preview(client, workspace, UUID(record.preview_id))
        except ApiConnectionError:
            return record
        except ApiError:
            path.unlink(missing_ok=True)
            return None
        if preview.state is PreviewState.stopped:
            path.unlink(missing_ok=True)
            return None
    return record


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
    from lazycloud.abstractions.endpoint import request_method

    return request_method([method.value for method in http.methods])


def _sync_archive(files: Mapping[str, Path], removed: Iterable[str]) -> bytes:
    buffer = io.BytesIO()
    with tarfile.open(fileobj=buffer, mode="w", format=tarfile.PAX_FORMAT) as archive:
        for name in removed:
            gone = tarfile.TarInfo(name)
            gone.pax_headers = {REMOVED_RECORD: "1"}
            archive.addfile(gone)
        for name, path in files.items():
            data = path.read_bytes()
            entry = tarfile.TarInfo(name)
            entry.size, entry.mode = len(data), path.stat().st_mode & 0o777
            archive.addfile(entry, io.BytesIO(data))
    return buffer.getvalue()


@dataclass
class WorkspaceSyncer:
    client: ApiClient
    workspace: str
    preview: UUID
    root: Path
    source: WorkloadSource
    architecture: LinuxArchitecture
    inputs: Collection[Path]
    snapshot: dict[str, FileState]
    terminal: Terminal
    debounce_seconds: float = DEFAULT_SYNC_DEBOUNCE_SECONDS
    _stop: threading.Event = field(default_factory=threading.Event, init=False)
    _thread: threading.Thread | None = field(default=None, init=False)
    _failure: Exception | None = field(default=None, init=False)
    _built: dict[str, str] = field(default_factory=dict, init=False)

    def start(self) -> None:
        self._thread = threading.Thread(target=self._run, name="serve-sync", daemon=True)
        self._thread.start()

    def stop(self) -> None:
        self._stop.set()
        if self._thread is not None:
            self._thread.join()

    def raise_if_failed(self) -> None:
        if self._failure is not None:
            raise ServeError(f"directory sync failed: {self._failure}") from self._failure

    def _run(self) -> None:
        try:
            wake = threading.Event()
            observer = watch_files(self.root, wake)
            self._watch_inputs(observer, wake)
            self.terminal.detail(f"Watching {len(self.snapshot)} files")
            wake.set()
            sync_changes(
                observer,
                lambda: _watched_files(self.root, self.inputs),
                self.snapshot,
                wake=wake,
                stop=self._stop,
                debounce_seconds=self.debounce_seconds,
                apply=lambda changed, removed: self._apply(changed, removed, observer, wake),
                detail=self.terminal.detail,
            )
        except Exception as exc:
            self._failure = exc

    def _watch_inputs(self, observer: BaseObserver, wake: threading.Event) -> None:
        watch_directories(
            observer,
            {
                directory
                for path in self.inputs
                if not (directory := path if path.is_dir() else path.parent).is_relative_to(
                    self.root
                )
            },
            wake,
        )

    def _apply(
        self, changed: list[str], removed: list[str], observer: BaseObserver, wake: threading.Event
    ) -> bool:
        files: dict[str, Path] = {}
        gone: list[str] = []
        built: dict[str, str] = {}
        if self.source.tree:
            files = {self._path(name): self.root / name for name in changed if _in_tree(name)}
            gone = [self._path(name) for name in removed if _in_tree(name)]
        if self.source.program is not None:
            try:
                program = self.source.program.build(self.architecture)
                self.inputs = self.source.program.inputs()
                self._watch_inputs(observer, wake)
            except ProgramError as exc:
                self.terminal.error(str(exc))
                self.terminal.warn("the last program that built keeps running")
                return False
            for name, path in program.items():
                with path.open("rb") as content:
                    built[name] = hashlib.file_digest(content, "sha256").hexdigest()
                if built[name] != self._built.get(name):
                    files[name] = path
        if files or gone:
            try:
                self._send(files, gone)
            except FileNotFoundError:
                return False
        self._built = built
        return True

    def _send(self, files: Mapping[str, Path], removed: Iterable[str]) -> None:
        if sum(path.stat().st_size for path in files.values()) <= MAX_SYNC_BYTES:
            body = _sync_archive(files, removed)
            sync_preview_files(self.client, self.workspace, self.preview, body)
            return
        with source_archive(files) as archive:
            self.client.store_source(self.workspace, archive.sha256, archive.path)
            sync_preview_files(
                self.client,
                self.workspace,
                self.preview,
                _sync_archive({}, removed),
                source=archive.sha256,
            )

    def _path(self, relative: str) -> str:
        return "/".join((*self.source.prefix, relative))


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
        if self.syncer is not None:
            self.syncer.start()
        try:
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
        try:
            # Ctrl-C can arrive twice: from the terminal and from a program that runs this.
            uninterrupted(lambda: stop_preview(self.client, self.workspace, self.preview.id))
        except SdkError as exc:
            self.terminal.warn(f"failed to stop serve container: {exc}")

    def _follow(self) -> None:
        after = 0
        reported = False
        while True:
            if self.syncer is not None:
                self.syncer.raise_if_failed()
            try:
                for entry in stream_preview_output(
                    self.client, self.workspace, self.preview.id, after=after, follow=True
                ):
                    reported = False
                    after = entry.id
                    self.terminal.write(
                        entry.data if entry.data.endswith("\n") else entry.data + "\n"
                    )
                    if self.syncer is not None:
                        self.syncer.raise_if_failed()
            except (ApiConnectionError, httpx.HTTPError):
                if not reported:
                    self.terminal.warn("serve attach connection lost; reconnecting")
                    reported = True
                time.sleep(self.reconnect_seconds)
                continue
            state = get_preview(self.client, self.workspace, self.preview.id)
            if state.state is PreviewState.stopped:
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
    inputs = program.inputs() if program is not None else ()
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
            client=client,
            workspace=selected,
            preview=preview.id,
            root=root,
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
