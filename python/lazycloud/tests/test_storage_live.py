from __future__ import annotations

import hashlib
import os
import uuid
from collections.abc import Iterator
from pathlib import Path
from typing import TypeVar

import pytest
from lazycloud.abstractions.artifact import ArtifactNotFoundError
from lazycloud.abstractions.disk import DiskOperationError

from lazycloud import Artifact, Disk, Volume
from tests.cli import invoke_cli, invoke_json
from tests.live import until_free
from tests.project import deploy_project

pytestmark = pytest.mark.usefixtures("live", "isolated_imports")
_APP = "storagelive"
T = TypeVar("T")


def _unique(prefix: str) -> str:
    return f"{prefix}-{uuid.uuid4().hex[:10]}"


def _sha256(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as source:
        while chunk := source.read(1024 * 1024):
            digest.update(chunk)
    return digest.hexdigest()


def _large_file(path: Path, size: int) -> Path:
    block = os.urandom(1024 * 1024)
    with path.open("wb") as target:
        for _ in range(size // len(block)):
            target.write(block)
        target.write(block[: size % len(block)])
    return path


@pytest.fixture
def volume() -> Iterator[Volume]:
    created = Volume(_unique("live"))
    created.create()
    yield created
    until_free(created.delete)


def test_volume_put_sends_large_files_in_parts(volume: Volume, tmp_path: Path) -> None:
    source = _large_file(tmp_path / "large.bin", 70 * 1024 * 1024 + 123)

    assert volume.put(source, "big/large.bin") == f"{volume.name}/big/large.bin"
    assert volume.stat("big/large.bin").size == source.stat().st_size
    copy = volume.get("big/large.bin", tmp_path / "copy.bin")
    assert _sha256(copy) == _sha256(source)


def test_volume_cli_commands(tmp_path: Path) -> None:
    name = _unique("cli")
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


def test_disks_list_and_refuse_deleting_a_missing_disk() -> None:
    missing = _unique("absent")
    disks = Disk.list()
    assert missing not in [disk.name for disk in disks]
    assert invoke_json("disk", "list") == [disk.model_dump(mode="json") for disk in disks]

    with pytest.raises(DiskOperationError, match="not found"):
        Disk(missing).delete()
    result = invoke_cli("--json", "disk", "delete", missing, "-y")
    assert result.exit_code != 0


ARTIFACT_APP = f"""\
import lazycloud

app = lazycloud.App("{_APP}")


@app.function(keep_warm=0)
def ping() -> str:
    return "pong"
"""


def test_artifacts_upload_in_parts_and_are_listed_searched_and_deleted_once(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    module = deploy_project(tmp_path / "project", monkeypatch, ARTIFACT_APP, prune=True)
    call = module.ping.spawn()
    assert call.get() == "pong"
    task_id = call.task_id

    report = tmp_path / "report.txt"
    report.write_text("quarterly", encoding="utf-8")
    artifact = Artifact.file(report)
    saved = artifact.save(task_id=task_id)

    folder = tmp_path / "plots"
    folder.mkdir()
    (folder / "a.csv").write_text("x,y\n", encoding="utf-8")
    zipped = Artifact(path=folder).save(task_id=task_id)

    large = Artifact(path=_large_file(tmp_path / "weights.bin", 65 * 1024 * 1024 + 7))
    large_saved = large.save(task_id=task_id)
    assert large.stat().size == large_saved.stat.size

    listed = invoke_json("artifact", "list", "--task-id", task_id)
    assert {item["id"] for item in listed["artifacts"]} == {
        saved.artifact_id,
        zipped.artifact_id,
        large_saved.artifact_id,
    }
    searched = invoke_json("artifact", "list", "--task-id", task_id, "--search", "PLOTS")
    assert [item["filename"] for item in searched["artifacts"]] == ["plots.zip"]
    assert invoke_json("artifact", "usage")["count"] >= 3

    assert invoke_json("artifact", "delete", zipped.artifact_id, "-y") == {
        "deleted": zipped.artifact_id
    }
    artifact.delete()
    large.delete()
    with pytest.raises(ArtifactNotFoundError):
        artifact.delete()
    assert invoke_json("artifact", "list", "--task-id", task_id)["artifacts"] == []
