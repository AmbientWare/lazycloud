from __future__ import annotations

import json
import pickle
from typing import Any

from lazycloud._shared.function_payloads import cloudpickle_bytes

_PICKLE_PROTOCOL_MARKER = 0x80


def encode_value(value: Any) -> bytes:
    encoded = _lossless_json(value)
    return encoded if encoded is not None else cloudpickle_bytes(value)


def decode_value(data: bytes) -> Any:
    if not data:
        return None
    if _is_pickle_stream(data):
        return pickle.loads(data)
    return json.loads(data.decode("utf-8"))


def _lossless_json(value: Any) -> bytes | None:
    try:
        encoded = json.dumps(value, separators=(",", ":"))
    except (TypeError, ValueError):
        return None
    if json.loads(encoded) != value or isinstance(value, tuple):
        return None
    return encoded.encode("utf-8")


def _is_pickle_stream(data: bytes) -> bool:
    return data[0] == _PICKLE_PROTOCOL_MARKER


__all__ = ["decode_value", "encode_value"]
