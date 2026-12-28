from __future__ import annotations

import os
import zipfile
from pathlib import Path

import pytest
from lazycloud.source_sync import (
    SOURCE_IGNORE_FILE,
    collect_source_files,
    source_archive,
    source_files,
)

pytestmark = pytest.mark.usefixtures("isolated_imports")


def test_source_sync_always_excludes_the_baseline_and_applies_the_ignore_file_as_gitignore(
    tmp_path: Path,
) -> None:
    (tmp_path / SOURCE_IGNORE_FILE).write_text(
        "data/\nbuild/\n**/generated/*.json\n*.log\n!keep.log\n!.lazycloud/\n",
        encoding="utf-8",
    )
    for name in (
        "app.py",
        "data/rows.csv",
        ".venv/lib/site.py",
        ".git/HEAD",
        ".env",
        ".lazycloud/app",
        ".idea/workspace.xml",
        "build/out.txt",
        "build.py",
        "pkg/generated/schema.json",
        "pkg/generated/schema.py",
        "debug.log",
        "keep.log",
    ):
        (tmp_path / name).parent.mkdir(parents=True, exist_ok=True)
        (tmp_path / name).write_text("", encoding="utf-8")

    files = [path.relative_to(tmp_path).as_posix() for path in collect_source_files(tmp_path)]

    assert sorted(files) == [
        ".idea/workspace.xml",
        "app.py",
        "build.py",
        "keep.log",
        "pkg/generated/schema.py",
    ]


def test_a_file_the_commands_own_output_is_redirected_into_is_not_source(tmp_path: Path) -> None:
    (tmp_path / "app.py").write_text("", encoding="utf-8")
    stdout = os.dup(1)
    with (tmp_path / "out.serve.txt").open("w", encoding="utf-8") as redirected:
        os.dup2(redirected.fileno(), 1)
        try:
            files = collect_source_files(tmp_path)
        finally:
            os.dup2(stdout, 1)
            os.close(stdout)

    assert [path.name for path in files] == ["app.py"]


def test_an_archived_file_keeps_its_place_in_its_package_and_whether_it_can_run(
    tmp_path: Path,
) -> None:
    (tmp_path / "app.py").write_text("", encoding="utf-8")
    script = tmp_path / "run.sh"
    script.write_text("#!/bin/sh\n", encoding="utf-8")
    script.chmod(0o755)

    with (
        source_archive(source_files(tmp_path, archive_prefix=("billing",))) as archive,
        zipfile.ZipFile(archive.path) as packed,
    ):
        runs = {item.filename: bool(item.external_attr >> 16 & 0o111) for item in packed.infolist()}

    assert runs == {"billing/app.py": False, "billing/run.sh": True}
