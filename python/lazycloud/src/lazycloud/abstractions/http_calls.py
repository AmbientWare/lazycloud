from __future__ import annotations

import json
from collections.abc import Iterable, Mapping
from dataclasses import dataclass, field
from typing import TYPE_CHECKING, Any, Literal, Protocol, TypeAlias, cast, get_args
from urllib.parse import urlencode

from pydantic import JsonValue

from lazycloud._shared.serialization import Reference, no_reference, to_json_value
from lazycloud.control import api_client, require_workspace, resolve_control_client_config
from lazycloud.env import is_local
from lazycloud.exceptions import (
    ApiConnectionError,
    ApiError,
    ConfigurationError,
    FunctionOperationError,
    WorkloadNotFoundError,
)
from lazycloud.json_contracts import parse_json_value

if TYPE_CHECKING:
    from lazycloud.clients.api import ApiClient

Via: TypeAlias = Literal["any", "preview", "deployed"]
QueryParameters: TypeAlias = Mapping[str, object] | Iterable[tuple[str, object]]

_REQUEST_MARGIN_SECONDS = 30.0


@dataclass(frozen=True, slots=True)
class RequestTarget:
    """Which running copy of a workload answers a request."""

    via: Via = "any"
    name: str | None = None
    version: int | None = None

    def __post_init__(self) -> None:
        if self.via not in get_args(Via):
            raise ValueError(f"via must be one of: {', '.join(get_args(Via))}")
        if self.via == "preview" and self.names_deployment:
            raise ValueError("name and version choose a deployment; leave them out with a preview")

    @property
    def names_deployment(self) -> bool:
        return self.name is not None or self.version is not None


@dataclass(frozen=True, slots=True)
class Response:
    """What a workload answered."""

    status_code: int
    headers: Mapping[str, list[str]]
    body: bytes
    url: str

    def json(self) -> JsonValue:
        """The body read as JSON."""
        return parse_json_value(self.body.decode("utf-8"))


@dataclass(frozen=True, slots=True)
class Reply:
    """What an endpoint returns to choose its status or headers.

    `body` is sent as a plain result is: text and bytes as they are, the rest as JSON.
    """

    body: Any
    status_code: int = 200
    headers: Mapping[str, str] = field(default_factory=dict[str, str])


def is_json(response: Response) -> bool:
    declared = response.headers.get("content-type", [""])[0]
    media = declared.partition(";")[0].strip().lower()
    return media == "application/json" or media.endswith("+json")


def answer_value(response: Response) -> JsonValue:
    """The answer's JSON, or its text when it is not JSON."""
    return response.json() if is_json(response) else response.body.decode("utf-8")


def successful(response: Response) -> Response:
    """The answer, unless its status says the request failed, which raises ApiError."""
    if 200 <= response.status_code < 300:
        return response
    from pydantic import ValidationError

    from lazycloud.contracts.api import Error

    code = None
    message = response.body.decode("utf-8", errors="replace") or "the answer has no body"
    try:
        refusal = Error.model_validate_json(response.body)
    except ValidationError:
        try:
            described = response.json()
        except ValueError:
            described = None
        if isinstance(described, dict) and isinstance(detail := described.get("detail"), str):
            message = detail
    else:
        code, message = refusal.code, refusal.message
    raise ApiError(status_code=response.status_code, code=code, message=message)


class HttpWorkload(Protocol):
    _app: str
    _workspace: str | None
    name: str
    timeout: int | None
    authorized: bool


def send_to_workload(
    workload: HttpWorkload,
    kind: Literal["endpoint", "web"],
    target: RequestTarget,
    *,
    method: str,
    path: str = "",
    query: QueryParameters | None = None,
    headers: Mapping[str, object] | None = None,
    body: bytes | str | None = None,
    json: object | None = None,
) -> Response:
    """Send one request to the copy of an app's own workload that `target` chooses."""
    config = resolve_control_client_config(workspace=workload._workspace, timeout_seconds=30)
    client = api_client(config)
    workspace = require_workspace(config)
    url = _preview_url(workload, kind, target, client=client, workspace=workspace)
    if url is not None:
        authorized = workload.authorized
    else:
        url, authorized = deployed_address(
            client, workspace, workload._app, kind, target.name or workload.name, target.version
        )
    return send_request(
        url,
        method=method,
        path=path,
        query=query,
        headers=headers,
        body=body,
        json=json,
        token=config.token if authorized else None,
        timeout=workload.timeout,
    )


def _preview_url(
    workload: HttpWorkload, kind: str, target: RequestTarget, *, client: ApiClient, workspace: str
) -> str | None:
    from lazycloud.abstractions.serve import read_serve_preview

    if target.via != "deployed" and not target.names_deployment and is_local():
        preview = read_serve_preview(
            kind=kind, name=workload.name, app=workload._app, workspace=workspace, client=client
        )
        if preview is not None:
            return preview.url
    if target.via == "preview":
        raise ConfigurationError(
            f"no preview of {kind} {workload._app}.{workload.name} is running; "
            "start one with `lazycloud serve`"
        )
    return None


def deployed_address(
    client: ApiClient,
    workspace: str,
    app: str,
    kind: Literal["endpoint", "web"],
    name: str,
    version: int | None = None,
) -> tuple[str, bool]:
    """A deployed workload's URL, and whether requests to it need a token."""
    from lazycloud.contracts.api import WorkloadKind

    try:
        workload = client.get_workload(workspace, app, WorkloadKind(kind), name, version=version)
    except ApiError as exc:
        if exc.status_code == 404:
            raise WorkloadNotFoundError(f"{app}.{name}", version=version) from exc
        raise
    if workload.http is None:
        raise FunctionOperationError(f"{kind} {app}.{name} has no HTTP address")
    url = workload.http.version_url if version is not None else workload.http.url
    return url, workload.release.spec.authorized is not False


def request_method(methods: Iterable[str]) -> str:
    selected = [method.strip().upper() for method in methods if method.strip()]
    return "POST" if "POST" in selected or not selected else selected[0]


def call_body(
    args: tuple[object, ...], kwargs: Mapping[str, object], *, reference: Reference = no_reference
) -> dict[str, JsonValue]:
    return {
        "args": to_json_value(args, reference=reference),
        "kwargs": to_json_value(kwargs, reference=reference),
    }


def parameter_texts(value: object) -> list[str]:
    sent = to_json_value(value)
    return [
        item if isinstance(item, str) else json.dumps(item, ensure_ascii=False)
        for item in (sent if isinstance(sent, list) else [sent])
        if item is not None
    ]


def send_request(
    url: str,
    *,
    method: str,
    path: str = "",
    query: QueryParameters | None = None,
    headers: Mapping[str, object] | None = None,
    body: bytes | str | None = None,
    json: object | None = None,
    token: str | None,
    timeout: int | None,
) -> Response:
    import httpx

    if body is not None and json is not None:
        raise ValueError("a request has a body or json, not both")
    address = url.rstrip("/") + "/" + path.lstrip("/") if path else url
    request_headers = {
        name: ",".join(texts)
        for name, value in (headers or {}).items()
        if (texts := parameter_texts(value))
    }
    if token and not any(key.lower() == "authorization" for key in request_headers):
        request_headers["Authorization"] = f"Bearer {token}"
    given = (
        cast("Mapping[str, object]", query).items() if isinstance(query, Mapping) else query or ()
    )
    if parameters := [(name, text) for name, value in given for text in parameter_texts(value)]:
        address += ("&" if "?" in address else "?") + urlencode(parameters)
    try:
        response = httpx.request(
            method.upper(),
            address,
            json=json,
            content=body,
            headers=request_headers,
            timeout=httpx.Timeout(30.0, read=(timeout or 180) + _REQUEST_MARGIN_SECONDS),
            follow_redirects=False,
        )
    except httpx.HTTPError as exc:
        raise ApiConnectionError(method.upper(), address, str(exc) or type(exc).__name__) from exc
    grouped: dict[str, list[str]] = {}
    for key, value in response.headers.multi_items():
        grouped.setdefault(key, []).append(value)
    return Response(
        status_code=response.status_code,
        headers=grouped,
        body=response.content,
        url=str(response.url),
    )


__all__ = [
    "QueryParameters",
    "Reply",
    "RequestTarget",
    "Response",
    "Via",
    "answer_value",
    "call_body",
    "deployed_address",
    "is_json",
    "parameter_texts",
    "request_method",
    "send_request",
    "send_to_workload",
    "successful",
]
