import subprocess
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[3]


@pytest.mark.parametrize("profile", ["api", "app", "runner"])
def test_generated_models_match_the_contracts(profile: str) -> None:
    result = subprocess.run(
        [sys.executable, "-m", "datamodel_code_generator", "--profile", profile, "--check"],
        cwd=ROOT,
        capture_output=True,
        text=True,
        check=False,
    )
    assert result.returncode == 0, result.stdout + result.stderr
