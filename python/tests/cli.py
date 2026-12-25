from __future__ import annotations

import json
from typing import Any

from lazycloud.cli.main import build_public_cli
from typer.testing import CliRunner, Result

cli = build_public_cli()


def invoke_cli(*args: str) -> Result:
    return CliRunner().invoke(cli, list(args))


def invoke_json(*args: str) -> Any:
    result = invoke_cli("--json", *args)
    assert result.exit_code == 0, (result.output, result.exception)
    return json.loads(result.stdout)
