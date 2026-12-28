from __future__ import annotations

import uuid
from pathlib import Path

import pytest

from tests.cli import invoke_json

pytestmark = pytest.mark.usefixtures("live", "isolated_imports")


def test_volume_cli_commands(tmp_path: Path) -> None:
    name = f"cli-{uuid.uuid4().hex[:10]}"
    created = invoke_json("volume", "create", name)
    assert created["name"] == name
    try:
        assert name in [item["name"] for item in invoke_json("volume", "list")]

        for file_name in ("a.txt", "b.txt", "skip.md"):
            (tmp_path / file_name).write_text(file_name, encoding="utf-8")
        uploaded = invoke_json("cp", str(tmp_path / "*.txt"), f"{name}/docs")
        assert uploaded["copied"] == [f"{name}/docs/a.txt", f"{name}/docs/b.txt"]

        listing = invoke_json("ls", f"lazycloud://{name}/docs")
        assert [(item["path"], item["size"]) for item in listing] == [
            ("docs/a.txt", 5),
            ("docs/b.txt", 5),
        ]

        target = tmp_path / "download"
        target.mkdir()
        downloaded = invoke_json("cp", f"lazycloud://{name}/docs/a.txt", f"{target}/")
        assert downloaded["destination"] == str((target / "a.txt").resolve())
        assert (target / "a.txt").read_text(encoding="utf-8") == "a.txt"

        assert invoke_json("mv", f"{name}/docs/a.txt", f"{name}/docs/c.txt") == {
            "new_path": f"{name}/docs/c.txt"
        }
        assert invoke_json("rm", f"{name}/docs") == {"deleted": ["docs/b.txt", "docs/c.txt"]}
    finally:
        assert invoke_json("volume", "delete", name, "-y") == {"name": name, "deleted": True}
    assert name not in [item["name"] for item in invoke_json("volume", "list")]
