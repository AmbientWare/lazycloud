from __future__ import annotations

import json
from pathlib import Path

from lazycloud._shared.serialization import to_json_value
from lazycloud.cli.components.errors import ClientError


def write_result(value: object, path: Path) -> None:
    match path.suffix.lower():
        case ".json":
            text = json.dumps(to_json_value(value), indent=2, sort_keys=True)
        case ".txt":
            text = value if isinstance(value, str) else json.dumps(to_json_value(value))
        case _:
            raise ClientError(
                f"cannot save a result as {path.name!r}",
                type="result_output_unsupported",
                title="Unsupported result file",
                hint="Use a .json or .txt file name.",
            )
    path.write_text(text + "\n", encoding="utf-8")


__all__ = ["write_result"]
