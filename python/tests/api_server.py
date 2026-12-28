from __future__ import annotations

import json
import re
import signal
import threading
from collections.abc import Callable, Iterable, Iterator
from contextlib import contextmanager
from dataclasses import dataclass, field
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from threading import Thread
from typing import Any, ClassVar
from urllib.parse import parse_qs, urlsplit

from tests.records import APP_ID, NOW, RELEASE_ID, app_record, image_record

TOKEN = "lc_test-token-0123456789"
WORKSPACE = "team"
TEAM = f"/v1/workspaces/{WORKSPACE}"


@dataclass(frozen=True)
class ApiRequest:
    method: str
    path: str
    query: dict[str, list[str]]
    headers: dict[str, str]
    body: bytes

    def json(self) -> Any:
        return json.loads(self.body)


class StreamAborted(Exception):
    pass


Reply = tuple[int, dict[str, str], bytes | Iterable[bytes]]
Route = Callable[[ApiRequest], Reply]


def json_reply(payload: object, status: int = 200) -> Reply:
    return status, {"Content-Type": "application/json"}, json.dumps(payload).encode()


def error_reply(code: str, message: str, status: int) -> Reply:
    return json_reply({"code": code, "message": message}, status)


@dataclass
class FakeApi:
    url: str = ""
    routes: list[tuple[str, re.Pattern[str], Route]] = field(default_factory=list)
    requests: list[ApiRequest] = field(default_factory=list)

    def route(self, method: str, pattern: str) -> Callable[[Route], Route]:
        def register(handler: Route) -> Route:
            self.routes.insert(0, (method, re.compile(pattern), handler))
            return handler

        return register

    def calls(self, method: str, pattern: str) -> list[ApiRequest]:
        compiled = re.compile(pattern)
        return [r for r in self.requests if r.method == method and compiled.fullmatch(r.path)]


class _Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    # Headers and body are separate writes; with Nagle on, the body waits for
    # the client's delayed acknowledgement of the headers.
    disable_nagle_algorithm = True
    api: ClassVar[FakeApi]

    def log_message(self, format: str, *args: object) -> None:
        return None

    def do_GET(self) -> None:
        self._dispatch()

    def do_POST(self) -> None:
        self._dispatch()

    def do_PUT(self) -> None:
        self._dispatch()

    def do_PATCH(self) -> None:
        self._dispatch()

    def do_DELETE(self) -> None:
        self._dispatch()

    def _dispatch(self) -> None:
        parts = urlsplit(self.path)
        length = int(self.headers.get("Content-Length") or 0)
        request = ApiRequest(
            method=self.command,
            path=parts.path,
            query=parse_qs(parts.query),
            headers={name.lower(): value for name, value in self.headers.items()},
            body=self.rfile.read(length) if length else b"",
        )
        api = self.api
        api.requests.append(request)
        for method, pattern, handler in api.routes:
            if method == request.method and pattern.fullmatch(request.path):
                try:
                    status, headers, body = handler(request)
                except StreamAborted:
                    self.close_connection = True
                    return
                break
        else:
            status, headers, body = error_reply("not_found", "no such route", 404)
        self.send_response(status)
        for name, value in headers.items():
            self.send_header(name, value)
        if isinstance(body, bytes):
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            return
        self.send_header("Transfer-Encoding", "chunked")
        self.end_headers()
        try:
            for chunk in body:
                self.wfile.write(f"{len(chunk):x}\r\n".encode() + chunk + b"\r\n")
                self.wfile.flush()
        except StreamAborted:
            self.close_connection = True
            return
        self.wfile.write(b"0\r\n\r\n")


def serve_sources(api: FakeApi, stored: set[str], *, workspace: str = TEAM) -> None:
    @api.route("POST", f"{workspace}/sources")
    def sources(request: ApiRequest) -> Reply:
        sha: str = request.json()["sha256"]
        state: dict[str, object] = {"sha256": sha, "present": sha in stored}
        if sha not in stored:
            state["upload"] = {
                "url": f"{api.url}/upload/{sha}",
                "method": "PUT",
                "headers": {"x-amz-checksum-sha256": sha},
                "expires_at": "2026-09-30T12:00:00Z",
            }
        return json_reply(state)

    @api.route("PUT", "/upload/[0-9a-f]{64}")
    def upload(request: ApiRequest) -> Reply:
        stored.add(request.path.rsplit("/", 1)[1])
        return 200, {}, b""


def serve_deployment(api: FakeApi, stored: set[str], *, workspace: str = TEAM) -> None:
    apps = f"{workspace}/apps/[^/]+"

    def release(spec: dict[str, Any], **extra: object) -> dict[str, object]:
        return {"id": RELEASE_ID, "name": spec["name"], "created_at": NOW, "spec": spec, **extra}

    @api.route("POST", f"{workspace}/images/resolve")
    def resolve(request: ApiRequest) -> Reply:
        definition: dict[str, Any] = request.json()
        image = image_record(
            ready=True,
            python_version=definition.get("python_version"),
            architecture=definition["architecture"],
        )
        return json_reply({"image": image})

    api.route("GET", f"{workspace}/machines")(lambda request: json_reply({"machines": []}))

    serve_sources(api, stored, workspace=workspace)

    @api.route("POST", f"{apps}/deployment-plan")
    def plan(request: ApiRequest) -> Reply:
        body: dict[str, Any] = request.json()
        items: list[dict[str, object]] = [
            {"kind": item["kind"], "name": item["name"], "action": "add", "versions": 0}
            for item in body["workloads"]
        ]
        return json_reply(
            {"app": request.path.split("/")[5], "prune": body.get("prune", False), "items": items}
        )

    @api.route("POST", f"{apps}/deployments")
    def deploy(request: ApiRequest) -> Reply:
        workloads: list[dict[str, Any]] = request.json()["workloads"]
        releases: list[dict[str, object]] = []
        for spec in workloads:
            url = {"url": f"https://{spec['name']}.example.test"} if spec["kind"] == "pod" else {}
            releases.append(release(spec, version=1, **url))
        return json_reply(
            {
                "app": app_record(APP_ID, name=request.path.split("/")[5], workloads=len(releases)),
                "releases": releases,
                "pruned": [],
                "removed_versions": 0,
            }
        )

    api.route("POST", f"{apps}/releases")(lambda request: json_reply(release(request.json())))


def press_ctrl_c() -> None:
    main = threading.main_thread().ident
    assert main is not None
    signal.pthread_kill(main, signal.SIGINT)


@contextmanager
def running_fake_api() -> Iterator[FakeApi]:
    api = FakeApi()
    handler = type("_BoundHandler", (_Handler,), {"api": api})
    server = ThreadingHTTPServer(("127.0.0.1", 0), handler)
    server.daemon_threads = True
    api.url = f"http://127.0.0.1:{server.server_address[1]}"
    # The stdlib's 500 ms default is also the delay before shutdown notices it.
    thread = Thread(target=server.serve_forever, kwargs={"poll_interval": 0.01}, daemon=True)
    thread.start()
    try:
        yield api
    finally:
        server.shutdown()
        server.server_close()
        thread.join(timeout=2)
        assert not thread.is_alive(), "test HTTP server did not stop"
