from __future__ import annotations

import importlib
import sys
import uuid
from pathlib import Path
from types import ModuleType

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
