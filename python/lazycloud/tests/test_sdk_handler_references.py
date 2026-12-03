from __future__ import annotations

import subprocess
import sys
from pathlib import Path

import pytest

pytestmark = pytest.mark.usefixtures("isolated_imports")


def test_a_function_in_a_script_run_as_main_deploys_under_its_importable_module_path(
    tmp_path: Path,
) -> None:
    package = tmp_path / "pkg"
    package.mkdir()
    (package / "__init__.py").write_text("", encoding="utf-8")
    script = package / "entry.py"
    script.write_text(
        """
from lazycloud.references import dotted_reference


def fn():
    return 1


if __name__ == "__main__":
    print(dotted_reference(fn))
""",
        encoding="utf-8",
    )

    result = subprocess.run(
        [sys.executable, "pkg/entry.py"],
        cwd=tmp_path,
        capture_output=True,
        text=True,
        check=True,
    )

    assert result.stdout.strip() == "pkg.entry:fn"
