from __future__ import annotations

from lazycloud.cli.main import build_public_cli
from typer.testing import CliRunner, Result

cli = build_public_cli()


def invoke_cli(*args: str) -> Result:
    return CliRunner().invoke(cli, list(args))
