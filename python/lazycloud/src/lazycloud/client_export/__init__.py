"""Typed packages that call an app's deployed workloads from another project.

`contracts` reads what the workloads take and return, and `schemas` the types
in it; each language has a writer that turns those into files.
"""

from __future__ import annotations

import json
from pathlib import Path
from typing import TypedDict

from lazycloud._shared.app_slug import validate_app_slug
from lazycloud.client_export.contracts import OpenApiSources, read_app
from lazycloud.client_export.schemas import ClientGenerationError
from lazycloud.client_handles import ResourceKind
from lazycloud.control import api_client, require_workspace, resolve_control_client_config
from lazycloud.json_contracts import JsonValue, parse_json_object, validate_json_object
from lazycloud.programs.languages import DEFAULT_LANGUAGE, LANGUAGES

_LOCK_FILE = "lazycloud-clients.lock.json"


class ExportedResource(TypedDict):
    name: str
    kind: str
    deployment_version: int
    release_id: str


class ClientPackageExport(TypedDict):
    app: str
    workspace: str
    language: str
    version: str
    package: str
    path: str
    resources: list[ExportedResource]
    web_without_schema: list[str]


def write_client_package(
    *,
    app: str,
    workspace: str | None,
    language: str = DEFAULT_LANGUAGE,
    output: Path | None = None,
    openapi: OpenApiSources | None = None,
) -> ClientPackageExport:
    slug = validate_app_slug(app)
    output = output or LANGUAGES[language].clients
    lock = _read_lock(output, language)
    config = resolve_control_client_config(workspace=workspace)
    selected_workspace = require_workspace(config)
    with api_client(config) as client:
        exported = read_app(
            client,
            selected_workspace,
            slug,
            openapi=openapi or OpenApiSources(),
        )
    written = LANGUAGES[language].write_clients(output, exported, [*lock, slug])
    manifests = [item.manifest for item in exported.resources]
    lock[slug] = validate_json_object(
        {
            "app": slug,
            "workspace": selected_workspace,
            "language": language,
            "version": exported.version,
            "resources": [item.model_dump(mode="json") for item in manifests],
        }
    )
    (output / _LOCK_FILE).write_text(
        json.dumps(lock, indent=2, sort_keys=True) + "\n", encoding="utf-8"
    )
    return {
        "app": slug,
        "workspace": selected_workspace,
        "language": language,
        "version": exported.version,
        "package": written.name,
        "path": str(written.path),
        "resources": [
            {
                "name": item.name,
                "kind": item.kind.value,
                "deployment_version": item.deployment_version,
                "release_id": str(item.release_id),
            }
            for item in manifests
        ],
        "web_without_schema": [
            item.manifest.name
            for item in exported.resources
            if item.manifest.kind is ResourceKind.Web and item.routes is None
        ],
    }


def _read_lock(output: Path, language: str) -> dict[str, JsonValue]:
    path = output / _LOCK_FILE
    if not path.exists():
        return {}
    lock = parse_json_object(path.read_text(encoding="utf-8"))
    for entry in lock.values():
        if not isinstance(entry, dict) or entry.get("language") != language:
            raise ClientGenerationError(
                f"{output} holds packages exported in another language or by an earlier version; "
                "delete it, or name another directory with --output"
            )
    return lock


__all__ = [
    "ClientGenerationError",
    "ClientPackageExport",
    "OpenApiSources",
    "write_client_package",
]
