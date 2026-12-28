from __future__ import annotations

import importlib
import json
import sys
import uuid
from pathlib import Path
from types import ModuleType
from typing import Any

import pytest


def import_project(
    directory: Path, monkeypatch: pytest.MonkeyPatch, module: str, source: str
) -> ModuleType:
    (directory / f"{module}.py").write_text(source, encoding="utf-8")
    monkeypatch.chdir(directory)
    monkeypatch.setattr(sys, "path", [str(directory), *sys.path])
    sys.modules.pop(module, None)
    return importlib.import_module(module)


def deploy_project(
    directory: Path, monkeypatch: pytest.MonkeyPatch, source: str, *, prune: bool = False
) -> ModuleType:
    directory.mkdir(parents=True, exist_ok=True)
    loaded = import_project(directory, monkeypatch, f"project_{uuid.uuid4().hex[:8]}", source)
    loaded.app.deploy(prune=prune, source_root=directory)
    return loaded


GO_MAIN = """\
package main

import (
	_ "embed"
	"os"
)

//go:embed manifest.json
var manifest []byte

func main() {
	if err := os.WriteFile(os.Getenv("LAZYCLOUD_DESCRIBE"), manifest, 0o600); err != nil {
		panic(err)
	}
}
"""


def go_program(*workloads: dict[str, Any], app: str = "billing") -> dict[str, str]:
    manifest: dict[str, object] = {
        "protocol_version": 1,
        "apps": [{"name": app, "workloads": list(workloads)}],
    }
    return {
        "go.mod": "module example.com/billing\n\ngo 1.16\n",
        "main.go": GO_MAIN,
        "manifest.json": json.dumps(manifest),
    }


def go_workload(name: str, kind: str = "function", **spec: object) -> dict[str, Any]:
    fields: dict[str, object] = {
        "kind": kind,
        "name": name,
        "resources": {"cpu_millis": 125, "memory_mib": 128},
    }
    if kind in {"pod", "sandbox"}:
        fields["pod"] = {"kind": kind}
    else:
        fields |= {"runtime": "go", "handler": name}
    image: dict[str, object] = {"definition": {}, "follows_machine": True}
    return {"spec": {**fields, **spec}, "image": image}


def write_files(directory: Path, files: dict[str, str]) -> None:
    for name, content in files.items():
        (directory / name).write_text(content, encoding="utf-8")


def use_go_sdk(directory: Path) -> None:
    repository = Path(__file__).parents[2]
    go = _directive(repository / "go" / "go.mod", "go")
    toolchain = _directive(repository / "go.mod", "toolchain")
    work = f"{go}\n\n{toolchain}\n\nuse (\n\t.\n\t{repository / 'go'}\n)\n"
    (directory / "go.work").write_text(work, encoding="utf-8")


def _directive(module: Path, name: str) -> str:
    lines = module.read_text(encoding="utf-8").splitlines()
    return next(line for line in lines if line.startswith(f"{name} "))
