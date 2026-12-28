from __future__ import annotations

import ast
import json
import re
import subprocess
import sys
from pathlib import Path

PACKAGE = Path(__file__).parents[1] / "src" / "lazycloud"
SAMPLE = re.compile(r"^```python\n(.*?)^```$", re.MULTILINE | re.DOTALL)


def test_every_sample_in_a_docstring_fits_the_sdk(tmp_path: Path) -> None:
    for path in (PACKAGE / "abstractions").glob("*.py"):
        for node in ast.walk(ast.parse(path.read_text(encoding="utf-8"))):
            if isinstance(node, ast.ClassDef | ast.FunctionDef):
                for sample in SAMPLE.findall(ast.get_docstring(node) or ""):
                    name = f"{path.stem}_{node.name}_{node.lineno}.py"
                    (tmp_path / name).write_text(sample, encoding="utf-8")
    config = tmp_path / "pyrightconfig.json"
    config.write_text(
        json.dumps({"typeCheckingMode": "standard", "reportMissingImports": "none"}),
        encoding="utf-8",
    )

    checked = subprocess.run(
        ["basedpyright", "-p", str(config), "--pythonpath", sys.executable],
        capture_output=True,
        text=True,
        check=False,
    )

    assert checked.returncode == 0, checked.stdout + checked.stderr
