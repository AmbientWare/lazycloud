from __future__ import annotations

import json
from collections.abc import Iterable, Mapping
from dataclasses import dataclass
from typing import TYPE_CHECKING, Any, Literal, TypeAlias, cast
from urllib.parse import urlencode

from pydantic import JsonValue

from lazycloud._shared.serialization import Reference, no_reference, to_json_value
from lazycloud.abstractions.metadata import lifecycle_hooks, retry_policy_spec
from lazycloud.control import api_client, require_workspace, resolve_control_client_config
from lazycloud.env import is_local
from lazycloud.exceptions import SdkError
from lazycloud.json_contracts import parse_json_value

if TYPE_CHECKING:
    from lazycloud._shared.tasks import RetryPolicy
    from lazycloud.abstractions.image import ImageBuildResult
    from lazycloud.clients.api import ApiClient
    from lazycloud.contracts.api import WorkloadSpec

InvocationTargetName: TypeAlias = Literal["auto", "served", "deployed"]
INVOCATION_TARGETS = ("auto", "served", "deployed")

_REQUEST_MARGIN_SECONDS = 30.0


class InvocationTargetError(SdkError):
    pass


@dataclass(frozen=True, slots=True)
class InvocationOptions:
    target: InvocationTargetName = "auto"
    deployment_name: str | None = None
    deployment_version: int | None = None


@dataclass(frozen=True, slots=True)
class EndpointResponse:
    status_code: int
    headers: Mapping[str, list[str]]
    content: bytes
    url: str

    @property
    def text(self) -> str:
        return self.content.decode("utf-8")

    def json(self) -> JsonValue:
        return parse_json_value(self.text)

    @property
    def is_json(self) -> bool:
        declared = self.headers.get("content-type", [""])[0]
        media = declared.partition(";")[0].strip().lower()
        return media == "application/json" or media.endswith("+json")


def text_answer(response: EndpointResponse) -> JsonValue:
    return response.json() if response.is_json else response.text


def http_workload_spec(
    owner: Any,
    *,
    kind: str,
    source_sha256: str,
    image: ImageBuildResult,
    concurrency: int | None,
    keep_warm: int | None,
    max_pending_tasks: int | None,
    retry_policy: RetryPolicy | None = None,
    route: str | None = None,
    methods: list[str] | None = None,
) -> WorkloadSpec:
    from lazycloud.abstractions.function import (
        autoscaler_spec,
        base_workload_spec,
        set_python_handler,
        validated_workload_spec,
    )
    from lazycloud.exceptions import FunctionOperationError

    http: dict[str, Any] = {"kind": kind}
    if owner.workers is not None:
        http["workers"] = owner.workers
    if route is not None:
        http["route"] = "/" + route.lstrip("/")
    if methods:
        http["methods"] = [method.strip().upper() for method in methods if method.strip()]
    if owner.domain:
        http["domain"] = owner.domain.strip().rstrip(".").lower()
    spec = base_workload_spec(
        owner,
        kind="endpoint" if kind == "endpoint" else "web",
        source_sha256=source_sha256,
        image=image,
    )
    set_python_handler(spec, owner.handler_reference())
    if concurrency is not None:
        spec["concurrency"] = concurrency
    spec["http"] = http
    if owner.timeout_seconds is not None:
        spec["timeout_seconds"] = owner.timeout_seconds
    if keep_warm is not None:
        spec["keep_warm_seconds"] = keep_warm
    if max_pending_tasks is not None:
        spec["max_pending_tasks"] = max_pending_tasks
    if owner.autoscaler is not None:
        spec["autoscaler"] = autoscaler_spec(owner.autoscaler)
    if retry_policy is not None:
        spec["retry_policy"] = retry_policy_spec(retry_policy)
    if owner.authorized is False:
        spec["authorized"] = False
    if owner.checkpoint_enabled:
        spec["checkpoint"] = {}
    contract = owner.client_contract()
    if contract is not None:
        spec["client_contract"] = contract.model_dump(mode="json", exclude_unset=True)
    hooks = lifecycle_hooks(owner)
    if hooks:
        spec["lifecycle_hooks"] = hooks
    return validated_workload_spec(
        spec, label=f"{kind} {owner.resource_name}", error=FunctionOperationError
    )


def resolve_url(
    owner: Any, *, kind: str, options: InvocationOptions
) -> tuple[str, str | None, float]:
    from lazycloud.abstractions.serve import read_serve_preview

    target = options.target.strip().lower()
    if target not in INVOCATION_TARGETS:
        raise InvocationTargetError(f"target must be one of: {', '.join(INVOCATION_TARGETS)}")
    names_deployment = options.deployment_name is not None or options.deployment_version is not None
    if names_deployment and target == "served":
        raise InvocationTargetError(
            "deployment_name and deployment_version can only be used with auto or deployed targets"
        )
    config = resolve_control_client_config(timeout_seconds=30)
    client = api_client(config)
    workspace = require_workspace(config)
    timeout = request_timeout(owner.timeout_seconds)
    name = owner.resource_name
    if target in {"auto", "served"} and not names_deployment and is_local():
        record = read_serve_preview(
            kind=kind,
            name=name,
            app=owner._app_slug,
            workspace=workspace,
            client=client,
        )
        if record is not None:
            token = config.token if owner.authorized is not False else None
            return record.url, token, timeout
        if target == "served":
            raise InvocationTargetError(f"no active served {kind} target found for {name}")
    url, authorized = deployed_address(
        client,
        workspace,
        owner._app_slug,
        kind,
        options.deployment_name or name,
        version=options.deployment_version,
    )
    return url, config.token if authorized else None, timeout


def deployed_address(
    client: ApiClient,
    workspace: str,
    app: str,
    kind: str,
    name: str,
    *,
    version: int | None = None,
) -> tuple[str, bool]:
    from lazycloud.contracts.api import WorkloadKind

    selected = WorkloadKind.endpoint if kind == "endpoint" else WorkloadKind.web
    workload = client.get_workload(workspace, app, selected, name, version=version)
    if workload.http is None:
        raise InvocationTargetError(f"{kind} {name} has no HTTP address")
    url = workload.http.version_url if version is not None else workload.http.url
    return url, workload.release.spec.authorized is not False


def request_timeout(timeout_seconds: int | None) -> float:
    return (timeout_seconds or 180) + _REQUEST_MARGIN_SECONDS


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
    json_body: object | None = None,
    data: bytes | str | None = None,
    headers: Mapping[str, object] | None = None,
    params: Mapping[str, object] | Iterable[tuple[str, object]] | None = None,
    token: str | None,
    timeout_seconds: float,
) -> EndpointResponse:
    import httpx

    target = url.rstrip("/") + "/" + path.lstrip("/") if path else url
    request_headers = {
        name: ",".join(texts)
        for name, value in (headers or {}).items()
        if (texts := parameter_texts(value))
    }
    if token and not any(key.lower() == "authorization" for key in request_headers):
        request_headers["Authorization"] = f"Bearer {token}"
    given = (
        cast("Mapping[str, object]", params).items()
        if isinstance(params, Mapping)
        else params or ()
    )
    if query := [(name, text) for name, value in given for text in parameter_texts(value)]:
        target += ("&" if "?" in target else "?") + urlencode(query)
    try:
        response = httpx.request(
            method.upper(),
            target,
            json=json_body if data is None else None,
            content=data,
            headers=request_headers,
            timeout=httpx.Timeout(30.0, read=timeout_seconds),
            follow_redirects=False,
        )
    except httpx.HTTPError as exc:
        from lazycloud.abstractions.endpoint import EndpointOperationError

        raise EndpointOperationError(f"{method.upper()} {target}: {exc}") from exc
    grouped: dict[str, list[str]] = {}
    for key, value in response.headers.multi_items():
        grouped.setdefault(key, []).append(value)
    return EndpointResponse(
        status_code=response.status_code,
        headers=grouped,
        content=response.content,
        url=str(response.url),
    )


__all__ = [
    "EndpointResponse",
    "InvocationOptions",
    "InvocationTargetError",
    "InvocationTargetName",
    "call_body",
    "deployed_address",
    "http_workload_spec",
    "parameter_texts",
    "request_method",
    "request_timeout",
    "resolve_url",
    "send_request",
    "text_answer",
]
