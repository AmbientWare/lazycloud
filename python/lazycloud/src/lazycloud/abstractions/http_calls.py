from __future__ import annotations

import json
from collections.abc import Iterable, Mapping
from contextvars import copy_context
from dataclasses import dataclass
from functools import partial
from queue import Empty, SimpleQueue
from threading import Thread
from typing import TYPE_CHECKING, Any, Literal, TypeAlias, cast, get_args
from urllib.parse import urlencode

from pydantic import JsonValue

from lazycloud._shared.arguments import read_result
from lazycloud._shared.requests import HeaderValues
from lazycloud._shared.serialization import Reference, no_reference, to_json_value
from lazycloud.control import ApiConnection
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

_REQUEST_SECONDS = 120
_ANSWER_MARGIN_SECONDS = 30.0
_LOOKUP_SECONDS = 30.0

lookup_connection = partial(ApiConnection, timeout_seconds=_LOOKUP_SECONDS)


@dataclass(frozen=True, slots=True)
class RequestTarget:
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


DEPLOYED = RequestTarget("deployed")


@dataclass(frozen=True, slots=True)
class Response:
    """What a workload answered."""

    status_code: int
    headers: Mapping[str, list[str]]
    """The values of each header, by its name in any case."""
    body: bytes
    url: str

    def json(self) -> JsonValue:
        """The body read as JSON."""
        return parse_json_value(self.body.decode("utf-8"))


def is_json(response: Response) -> bool:
    declared = response.headers.get("content-type", [""])[0]
    media = declared.partition(";")[0].strip().lower()
    return media == "application/json" or media.endswith("+json")


def answer_value(response: Response) -> JsonValue:
    return response.json() if is_json(response) else response.body.decode("utf-8")


def read_answer(response: Response, returns: Any) -> Any:
    from pydantic import TypeAdapter

    body = successful(response).body
    if returns is bytes:
        return body
    value = answer_value(response) if body else "" if returns is str else None
    return read_result(TypeAdapter(returns), value)


def successful(response: Response) -> Response:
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


def past_platform_timeout(workload_timeout: int | None) -> float:
    limit = _REQUEST_SECONDS if workload_timeout is None else workload_timeout
    return limit + _ANSWER_MARGIN_SECONDS


def send_within(
    timeout: int | None,
    connection: ApiConnection,
    kind: Literal["endpoint", "web"],
    app: str,
    name: str,
    *,
    workspace: str | None,
    method: str,
    path: str = "",
    query: QueryParameters | None = None,
    headers: Mapping[str, object] | None = None,
    body: bytes | str | None = None,
    json: object | None = None,
) -> Response:
    """An HTTP client's own timeouts each bound one read, and none the lookup of the address."""
    limit = _REQUEST_SECONDS if timeout is None else timeout
    answered: SimpleQueue[Response | BaseException] = SimpleQueue()

    def send() -> None:
        try:
            answered.put(
                send_to_workload(
                    connection,
                    kind,
                    app,
                    name,
                    workspace=workspace,
                    timeout=limit,
                    method=method,
                    path=path,
                    query=query,
                    headers=headers,
                    body=body,
                    json=json,
                )
            )
        except BaseException as exc:
            answered.put(exc)

    Thread(target=copy_context().run, args=(send,), name="lazycloud-request", daemon=True).start()
    try:
        answer = answered.get(timeout=limit)
    except Empty:
        raise ApiConnectionError(
            method.upper(), f"{app}.{name}", f"no answer within {limit} seconds"
        ) from None
    if isinstance(answer, BaseException):
        raise answer
    return answer


def send_to_workload(
    connection: ApiConnection,
    kind: Literal["endpoint", "web"],
    app: str,
    name: str,
    *,
    workspace: str | None,
    timeout: float,
    target: RequestTarget = DEPLOYED,
    authorized: bool = True,
    method: str,
    path: str = "",
    query: QueryParameters | None = None,
    headers: Mapping[str, object] | None = None,
    body: bytes | str | None = None,
    json: object | None = None,
) -> Response:
    """Send one request to what `target` chooses; `authorized` says whether a preview needs a token.

    A deployment says that itself.
    """
    client, selected = connection.session(workspace)
    url = _preview_url(kind, app, name, target, client=client, workspace=selected)
    if url is None:
        url, authorized = _deployed_address(
            client, selected, app, kind, target.name or name, target.version
        )
    return _send_request(
        url,
        method=method,
        path=path,
        query=query,
        headers=headers,
        body=body,
        json=json,
        token=client.token if authorized else None,
        timeout=timeout,
    )


def _preview_url(
    kind: str, app: str, name: str, target: RequestTarget, *, client: ApiClient, workspace: str
) -> str | None:
    from lazycloud.abstractions.serve import read_serve_preview

    if target.via != "deployed" and not target.names_deployment and is_local():
        preview = read_serve_preview(
            kind=kind, name=name, app=app, workspace=workspace, client=client
        )
        if preview is not None:
            return preview.url
    if target.via == "preview":
        raise ConfigurationError(
            f"no preview of {kind} {app}.{name} is running; start one with `lazycloud serve`"
        )
    return None


def _deployed_address(
    client: ApiClient,
    workspace: str,
    app: str,
    kind: Literal["endpoint", "web"],
    name: str,
    version: int | None,
) -> tuple[str, bool]:
    from lazycloud.contracts.api import WorkloadKind

    try:
        workload = client.get_workload(workspace, app, WorkloadKind(kind), name, version=version)
    except ApiError as exc:
        if exc.status_code == 404:
            reference = f"{app}.{name}" + (f"-v{version}" if version is not None else "")
            raise WorkloadNotFoundError(reference) from exc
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


def _send_request(
    url: str,
    *,
    method: str,
    path: str = "",
    query: QueryParameters | None = None,
    headers: Mapping[str, object] | None = None,
    body: bytes | str | None = None,
    json: object | None = None,
    token: str | None,
    timeout: float,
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
            timeout=httpx.Timeout(min(30.0, timeout), read=timeout),
            follow_redirects=False,
        )
    except httpx.HTTPError as exc:
        raise ApiConnectionError(method.upper(), address, str(exc) or type(exc).__name__) from exc
    return Response(
        status_code=response.status_code,
        headers=HeaderValues(response.headers.multi_items()),
        body=response.content,
        url=str(response.url),
    )


__all__ = [
    "QueryParameters",
    "RequestTarget",
    "Response",
    "Via",
    "answer_value",
    "call_body",
    "is_json",
    "lookup_connection",
    "parameter_texts",
    "past_platform_timeout",
    "read_answer",
    "request_method",
    "send_to_workload",
    "send_within",
    "successful",
]
