from __future__ import annotations

import json
from pathlib import Path

import typer
from pydantic import JsonValue

_SUFFIXES = {".json", ".txt"}


def result_path(path: Path | None) -> Path | None:
    if path is None:
        return None
    if path.suffix.lower() not in _SUFFIXES:
        raise typer.BadParameter(f"{path.name} is not a .json or .txt file name")
    if not path.parent.is_dir():
        raise typer.BadParameter(f"there is no directory {path.parent}")
    return path


def write_result(value: JsonValue, path: Path) -> None:
    if path.suffix.lower() == ".json":
        text = json.dumps(value, indent=2, sort_keys=True)
    else:
        text = value if isinstance(value, str) else json.dumps(value)
    path.write_text(text + "\n", encoding="utf-8")


__all__ = ["result_path", "write_result"]
