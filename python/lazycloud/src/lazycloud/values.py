from __future__ import annotations

import json
from typing import Any

from lazycloud._shared.serialization import to_json_value


def encode_value(value: Any) -> bytes:
    return json.dumps(
        to_json_value(value), ensure_ascii=False, allow_nan=False, separators=(",", ":")
    ).encode()


def decode_value(data: bytes) -> Any:
    return json.loads(data) if data else None


__all__ = ["decode_value", "encode_value"]
