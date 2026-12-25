"""Typed packages that call an app's deployed workloads from another project.

`contracts` reads what the workloads take and return, and `schemas` the types
in it; each language has a writer that turns those into files.
"""

from __future__ import annotations

import json
from enum import StrEnum
from pathlib import Path
from typing import TypedDict

from lazycloud._shared.app_slug import validate_app_slug
from lazycloud.client_export.contracts import OpenApiSources, read_app
from lazycloud.client_export.golang import GO
from lazycloud.client_export.python import PYTHON
from lazycloud.client_export.schemas import ClientGenerationError
from lazycloud.client_handles import ResourceKind
from lazycloud.control import api_client, require_workspace, resolve_control_client_config
from lazycloud.json_contracts import JsonValue, parse_json_object, validate_json_object

_LOCK_FILE = "lazycloud-clients.lock.json"


class ClientLanguage(StrEnum):
    Python = "python"
    Go = "go"


_WRITERS = {ClientLanguage.Python: PYTHON, ClientLanguage.Go: GO}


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
    skipped: dict[str, str]


def write_client_package(
    *,
    app: str,
    workspace: str | None,
    language: ClientLanguage = ClientLanguage.Python,
    output: Path | None = None,
    openapi: OpenApiSources | None = None,
) -> ClientPackageExport:
    """Write the app's package in `language`, and what it was made from to the lock file."""
    slug = validate_app_slug(app)
    writer = _WRITERS[language]
    output = output or writer.default_output
    lock = _read_lock(output, language)
    config = resolve_control_client_config(workspace=workspace)
    selected_workspace = require_workspace(config)
    with api_client(config) as client:
        exported = read_app(
            client,
            selected_workspace,
            slug,
            endpoint=config.endpoint,
            openapi=openapi or OpenApiSources(),
        )
    written = writer.write(output, exported, [*lock, slug])
    manifests = [item.manifest for item in exported.resources]
    lock[slug] = validate_json_object(
        {
            "app": slug,
            "workspace": selected_workspace,
            "language": language.value,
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
        "language": language.value,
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
        "skipped": written.skipped,
    }


def _read_lock(output: Path, language: ClientLanguage) -> dict[str, JsonValue]:
    path = output / _LOCK_FILE
    if not path.exists():
        return {}
    lock = parse_json_object(path.read_text(encoding="utf-8"))
    for entry in lock.values():
        # Locks written before Go packages existed name no language.
        held = entry.get("language", "python") if isinstance(entry, dict) else "python"
        if held != language.value:
            raise ClientGenerationError(
                f"{output} holds {held} packages; export {language.value} to another --output"
            )
    return lock


__all__ = [
    "ClientGenerationError",
    "ClientLanguage",
    "ClientPackageExport",
    "OpenApiSources",
    "write_client_package",
]
