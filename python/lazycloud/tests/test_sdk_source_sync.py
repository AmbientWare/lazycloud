from __future__ import annotations

import importlib
import os
import sys
import zipfile
from pathlib import Path

import pytest
from lazycloud._shared.callables import prepare_callable_arguments, result_reader
from lazycloud._shared.serialization import to_json_value
from lazycloud.references import module_source
from lazycloud.source_sync import (
    SOURCE_IGNORE_FILE,
    collect_source_files,
    source_archive,
    source_files,
)

from tests.cli import invoke_cli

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


def test_what_the_stack_installs_for_coding_agents_is_not_source_by_default(
    tmp_path: Path,
) -> None:
    (tmp_path / "app.py").write_text("", encoding="utf-8")
    assert invoke_cli("stack", "init", str(tmp_path)).exit_code == 0

    files = [path.relative_to(tmp_path).as_posix() for path in collect_source_files(tmp_path)]

    assert files == ["app.py"]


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


def test_prefixed_source_archive_round_trips_modes_and_a_type_with_one_module_identity(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    project = tmp_path / "project"
    source_root = project / "custom_source_test" / "trusted_execution"
    source_root.mkdir(parents=True)
    (source_root / "workloads.py").write_text(
        """from dataclasses import dataclass

@dataclass(frozen=True)
class OpaqueNumber:
    value: int

def opaque_square(value: OpaqueNumber) -> OpaqueNumber:
    if not isinstance(value, OpaqueNumber):
        raise TypeError("custom type lost its module identity")
    return OpaqueNumber(value.value * value.value)
""",
        encoding="utf-8",
    )
    module_name = "custom_source_test.trusted_execution.workloads"
    monkeypatch.setattr(sys, "path", [str(project), *sys.path])
    client_module = importlib.import_module(module_name)
    script = source_root / "run.sh"
    script.write_text("#!/bin/sh\n", encoding="utf-8")
    script.chmod(0o755)
    source = module_source(f"{module_name}:opaque_square", source_root)
    argument = to_json_value(client_module.OpaqueNumber(9))
    runner_root = tmp_path / "runner"
    runner_root.mkdir()
    with (
        source_archive(source_files(source_root, archive_prefix=source.prefix)) as archive,
        zipfile.ZipFile(archive.path) as packed,
        source_archive(source_files(source_root)) as unprefixed,
    ):
        packed.extractall(runner_root)
        modes = {Path(item.filename).name: item.external_attr >> 16 for item in packed.infolist()}
        assert modes["run.sh"] & 0o111, "an archived script cannot run"
        assert not modes["workloads.py"] & 0o111
        assert archive.sha256 != unprefixed.sha256, "one content in two layouts shares a digest"

    _clear_test_module(module_name)
    monkeypatch.setattr(
        sys,
        "path",
        [str(runner_root), *[entry for entry in sys.path if entry != str(project)]],
    )
    runner_module = importlib.import_module(module_name)
    args, _ = prepare_callable_arguments(runner_module.opaque_square, (argument,), {})
    assert type(args[0]) is runner_module.OpaqueNumber
    answer = to_json_value(runner_module.opaque_square(*args))

    _clear_test_module(module_name)
    monkeypatch.setattr(
        sys,
        "path",
        [str(project), *[entry for entry in sys.path if entry != str(runner_root)]],
    )
    restored_client_module = importlib.import_module(module_name)
    result = result_reader(restored_client_module.opaque_square)(answer)
    assert type(result) is restored_client_module.OpaqueNumber
    assert result == restored_client_module.OpaqueNumber(81)


def _clear_test_module(module_name: str) -> None:
    parts = module_name.split(".")
    for length in range(len(parts), 0, -1):
        sys.modules.pop(".".join(parts[:length]), None)
