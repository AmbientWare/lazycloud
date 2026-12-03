from __future__ import annotations

import importlib
import sys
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
