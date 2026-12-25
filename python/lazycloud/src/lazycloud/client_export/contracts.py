"""What an app's deployed workloads take and return."""

from __future__ import annotations

import hashlib
import json
from collections.abc import Mapping
from dataclasses import dataclass, field
from pathlib import Path

from lazycloud._shared.http.errors import HttpApiError, http_api_error_from_body
from lazycloud.client_export.schemas import ClientGenerationError
from lazycloud.client_handles import ResourceKind, ResourceManifest, WebHandle
from lazycloud.clients.api import ApiClient, pages
from lazycloud.contracts.api import (
    ClientContract,
    ClientParameter,
    ParameterKind,
    WorkloadDetail,
    WorkloadKind,
    WorkloadState,
)
from lazycloud.json_contracts import JsonValue, parse_json_object, validate_json_object

_PAGE_LIMIT = 1000
_EXPORTED_KINDS = {
    WorkloadKind.function: ResourceKind.Function,
    WorkloadKind.endpoint: ResourceKind.Endpoint,
    WorkloadKind.web: ResourceKind.Web,
}
_METHODS = frozenset({"get", "post", "put", "patch", "delete", "head", "options", "trace"})


@dataclass(frozen=True, slots=True)
class Route:
    """One operation of a web app's OpenAPI document."""

    name: str
    method: str
    path: str
    contract: ClientContract
    # Where each parameter goes: path, query, header or body.
    locations: Mapping[str, str]
    # Whether it may answer with something other than JSON.
    raw_response: bool


@dataclass(frozen=True, slots=True)
class Resource:
    manifest: ResourceManifest
    # None for a web app without an OpenAPI document, and for other kinds.
    routes: tuple[Route, ...] | None = None


@dataclass(frozen=True, slots=True)
class ExportedApp:
    name: str
    workspace: str
    endpoint: str
    version: str
    resources: tuple[Resource, ...]


@dataclass(frozen=True, slots=True)
class OpenApiSources:
    """Where to read a web app's document when it is not at /openapi.json, by web app name."""

    files: Mapping[str, Path] = field(default_factory=dict[str, Path])
    paths: Mapping[str, str] = field(default_factory=dict[str, str])


def read_app(
    client: ApiClient, workspace: str, app: str, *, endpoint: str, openapi: OpenApiSources
) -> ExportedApp:
    manifests = _deployed_resources(client, workspace, app)
    web = {item.name for item in manifests if item.kind is ResourceKind.Web}
    unknown = (openapi.files.keys() | openapi.paths.keys()) - web
    if unknown:
        raise ClientGenerationError("unknown web apps: " + ", ".join(sorted(unknown)))
    documents: list[dict[str, JsonValue]] = []
    resources: list[Resource] = []
    for manifest in manifests:
        document = (
            _openapi_document(manifest, openapi, endpoint=endpoint, workspace=workspace)
            if manifest.kind is ResourceKind.Web
            else None
        )
        if document is None:
            resources.append(Resource(manifest))
        else:
            documents.append(document)
            resources.append(Resource(manifest, _openapi_routes(document)))
    described: list[object] = [*(item.model_dump(mode="json") for item in manifests), *documents]
    raw = json.dumps(described, sort_keys=True, separators=(",", ":")).encode("utf-8")
    version = hashlib.sha256(raw).hexdigest()[:12]
    return ExportedApp(app, workspace, endpoint, version, tuple(resources))


def _deployed_resources(client: ApiClient, workspace: str, app: str) -> list[ResourceManifest]:
    resources: list[ResourceManifest] = []
    stale: list[str] = []
    for page in pages(
        lambda cursor: client.list_workloads(workspace, app=app, limit=_PAGE_LIMIT, cursor=cursor)
    ):
        for workload in page.workloads:
            kind = _EXPORTED_KINDS.get(workload.kind)
            if kind is None or workload.state is WorkloadState.deleted:
                continue
            if workload.release_id is None:
                continue
            detail = client.get_workload(workspace, app, workload.kind, workload.name)
            release = detail.release
            label = f"{kind.value}:{workload.name}"
            if release.version is None:
                raise ClientGenerationError(f"{label} has no deployed version")
            contract = None if kind is ResourceKind.Web else release.spec.client_contract
            if contract is None and kind is not ResourceKind.Web:
                stale.append(f"{label}@v{release.version}")
                continue
            resources.append(
                ResourceManifest.model_validate(
                    {
                        "app": app,
                        "name": workload.name,
                        "kind": kind,
                        "deployment_id": workload.id,
                        "deployment_version": release.version,
                        "release_id": release.id,
                        "client_contract": contract,
                        **_http_manifest(detail, kind, label),
                    }
                )
            )
    if stale:
        raise ClientGenerationError(
            f"client manifest for app {app!r} has callable deployments without typed "
            f"contracts: {', '.join(stale)}. Redeploy these resources with the current SDK "
            "and then run `lazycloud app export` again."
        )
    if not resources:
        msg = (
            f"app {app!r} has no deployed functions, endpoints or web apps "
            f"in workspace {workspace!r}"
        )
        raise ClientGenerationError(msg)
    return sorted(resources, key=lambda item: (item.name, item.kind.value))


def _http_manifest(detail: WorkloadDetail, kind: ResourceKind, label: str) -> dict[str, object]:
    if kind is ResourceKind.Function:
        return {}
    if detail.http is None:
        raise ClientGenerationError(f"{label} has no HTTP address")
    spec = detail.release.spec
    return {
        "url": detail.http.url,
        "methods": tuple(method.value for method in spec.http.methods) if spec.http else (),
        "authorized": spec.authorized is not False,
        "timeout_seconds": spec.timeout_seconds,
    }


def _openapi_document(
    resource: ResourceManifest, sources: OpenApiSources, *, endpoint: str, workspace: str
) -> dict[str, JsonValue] | None:
    file, path = sources.files.get(resource.name), sources.paths.get(resource.name)
    if file is not None:
        document = parse_json_object(file.read_text(encoding="utf-8"))
    else:
        schema_path = path or "/openapi.json"
        if not schema_path.startswith("/") or schema_path.startswith("//"):
            raise ClientGenerationError("OpenAPI paths must be relative to the web app")
        handle = WebHandle(resource, endpoint=endpoint, workspace=workspace)
        try:
            response = handle.request(method="GET", path=schema_path)
            if not 200 <= response.status_code < 300:
                raise http_api_error_from_body(
                    response.status_code, response.content.decode("utf-8", errors="replace")
                )
            document = validate_json_object(response.json())
        except HttpApiError as exc:
            if exc.status_code == 404 and path is None:
                return None
            raise ClientGenerationError(
                f"OpenAPI discovery failed for {resource.name}: {exc.detail or exc}"
            ) from exc
        except ValueError as exc:
            msg = f"OpenAPI discovery failed for {resource.name}: {exc}"
            raise ClientGenerationError(msg) from exc
    if not str(document.get("openapi", "")).startswith("3.") or not isinstance(
        document.get("paths"), dict
    ):
        raise ClientGenerationError(f"{resource.name} requires an OpenAPI 3 document")
    return document


def _openapi_object(value: JsonValue, label: str) -> dict[str, JsonValue]:
    if not isinstance(value, dict):
        raise ClientGenerationError(f"OpenAPI {label} must be an object")
    return value


def _openapi_reference(value: JsonValue, document: dict[str, JsonValue]) -> dict[str, JsonValue]:
    item = _openapi_object(value, "reference")
    seen: set[str] = set()
    while isinstance(reference := item.get("$ref"), str):
        if not reference.startswith("#/") or reference in seen:
            raise ClientGenerationError(f"unsupported OpenAPI reference: {reference}")
        seen.add(reference)
        resolved: JsonValue = document
        for part in reference[2:].split("/"):
            resolved = _openapi_object(resolved, "reference").get(
                part.replace("~1", "/").replace("~0", "~")
            )
        item = _openapi_object(resolved, "reference target")
    return item


def _openapi_schema(schema: JsonValue, document: dict[str, JsonValue]) -> dict[str, JsonValue]:
    """An OpenAPI schema as the JSON Schema a contract would hold."""

    def rewrite(value: JsonValue) -> JsonValue:
        if isinstance(value, list):
            return [rewrite(item) for item in value]
        if not isinstance(value, dict):
            return value
        result = {key: rewrite(item) for key, item in value.items()}
        reference = result.get("$ref")
        if isinstance(reference, str):
            if not reference.startswith("#/components/schemas/"):
                raise ClientGenerationError(f"unsupported OpenAPI schema reference: {reference}")
            result["$ref"] = reference.replace("#/components/schemas/", "#/$defs/", 1)
        if result.get("nullable") is True:
            del result["nullable"]
            return {"anyOf": [result, {"type": "null"}]}
        return result

    result = _openapi_object(rewrite(schema), "schema")
    components = _openapi_object(document.get("components", {}), "components")
    result["$defs"] = rewrite(components.get("schemas", {}))
    return result


def _optional(schema: dict[str, JsonValue]) -> dict[str, JsonValue]:
    return {"anyOf": [schema, {"type": "null"}], "$defs": schema.get("$defs", {})}


def _openapi_routes(document: dict[str, JsonValue]) -> tuple[Route, ...]:
    routes: list[Route] = []
    for path, path_value in _openapi_object(document.get("paths"), "paths").items():
        item = _openapi_reference(path_value, document)
        for method, operation_value in item.items():
            if method not in _METHODS:
                continue
            operation = _openapi_object(operation_value, "operation")
            name = str(operation.get("operationId") or f"{method}_{path}")
            parameters, locations = _openapi_parameters(name, item, operation, document)
            return_schema, raw_response = _openapi_return(operation, document)
            routes.append(
                Route(
                    name=name,
                    method=method.upper(),
                    path=path,
                    contract=ClientContract(parameters=parameters, return_schema=return_schema),
                    locations=locations,
                    raw_response=raw_response,
                )
            )
    return tuple(routes)


def _openapi_parameters(
    name: str,
    path_item: dict[str, JsonValue],
    operation: dict[str, JsonValue],
    document: dict[str, JsonValue],
) -> tuple[list[ClientParameter], dict[str, str]]:
    named: dict[tuple[str, str], dict[str, JsonValue]] = {}
    for source in (path_item, operation):
        raw_parameters = source.get("parameters", [])
        if not isinstance(raw_parameters, list):
            raise ClientGenerationError(f"OpenAPI parameters for {name} must be an array")
        for raw in raw_parameters:
            parameter = _openapi_reference(raw, document)
            named[str(parameter.get("name")), str(parameter.get("in"))] = parameter
    parameters: list[ClientParameter] = []
    locations: dict[str, str] = {}

    def add(parameter_name: str, location: str, schema: JsonValue, *, required: bool) -> None:
        if parameter_name in locations:
            raise ClientGenerationError(f"{name}: conflicting parameter name {parameter_name}")
        locations[parameter_name] = location
        declared = _openapi_schema(schema, document)
        parameters.append(
            ClientParameter(
                name=parameter_name,
                json_schema=declared if required else _optional(declared),
                required=required,
                kind=ParameterKind.keyword,
            )
        )

    for (parameter_name, location), parameter in named.items():
        if location not in {"path", "query", "header"}:
            raise ClientGenerationError(f"{name}: unsupported parameter location {location}")
        required = location == "path" or parameter.get("required") is True
        add(parameter_name, location, parameter.get("schema", {}), required=required)
    request_body = operation.get("requestBody")
    if request_body is not None:
        body = _openapi_reference(request_body, document)
        content = _openapi_object(body.get("content"), "request content")
        if "application/json" not in content:
            raise ClientGenerationError(f"{name}: typed request bodies require application/json")
        declared = _openapi_object(content["application/json"], "JSON body").get("schema", {})
        add("body", "body", declared, required=body.get("required") is True)
    return parameters, locations


def _openapi_return(
    operation: dict[str, JsonValue], document: dict[str, JsonValue]
) -> tuple[dict[str, JsonValue], bool]:
    responses = _openapi_object(operation.get("responses", {}), "responses")
    schemas: list[dict[str, JsonValue]] = []
    raw_response = False
    for status, response_value in responses.items():
        if not status.startswith("2"):
            continue
        response = _openapi_reference(response_value, document)
        content = _openapi_object(response.get("content", {}), "response content")
        if "application/json" in content:
            json_content = _openapi_object(content["application/json"], "JSON response")
            schemas.append(_openapi_schema(json_content.get("schema", {}), document))
        elif not content:
            schemas.append({"type": "null"})
        else:
            raw_response = True
    if len(schemas) == 1:
        return schemas[0], raw_response
    if schemas:
        definitions: dict[str, JsonValue] = {}
        for item in schemas:
            definitions |= _openapi_object(item.get("$defs", {}), "schemas")
        return {"anyOf": list(schemas), "$defs": definitions}, raw_response
    return {}, raw_response


__all__ = ["ExportedApp", "OpenApiSources", "Resource", "Route", "read_app"]
