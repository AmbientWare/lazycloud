from __future__ import annotations

import json
from pathlib import Path

from pydantic import JsonValue

from lazycloud._shared.serialization import to_json_value
from lazycloud.cli.components.errors import ClientError


def json_result(value: object) -> JsonValue:
    try:
        return to_json_value(value)
    except (TypeError, ValueError) as exc:
        raise ClientError(
            f"The call completed, but its result cannot be written as JSON: {exc}",
            type="result_not_json_serializable",
            title="Result has no JSON form",
            hint="Return JSON types from the function, or omit --json and --output.",
        ) from exc


def write_result(value: object, path: Path) -> None:
    match path.suffix.lower():
        case ".json":
            text = json.dumps(json_result(value), indent=2, sort_keys=True)
        case ".txt":
            text = value if isinstance(value, str) else json.dumps(json_result(value))
        case _:
            raise ClientError(
                f"cannot save a result as {path.name!r}",
                type="result_output_unsupported",
                title="Unsupported result file",
                hint="Use a .json or .txt file name.",
            )
    path.write_text(text + "\n", encoding="utf-8")


__all__ = ["json_result", "write_result"]
