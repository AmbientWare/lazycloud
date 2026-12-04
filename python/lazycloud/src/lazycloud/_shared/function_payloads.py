from __future__ import annotations

import io
import pickle
from enum import StrEnum
from typing import Any

import cloudpickle


class FunctionPayloadEncoding(StrEnum):
    Json = "json"
    Cloudpickle = "cloudpickle"


def cloudpickle_bytes(value: Any) -> bytes:
    stream = io.BytesIO()
    pickle.Pickler.dump(cloudpickle.CloudPickler(stream), value)
    return stream.getvalue()


__all__ = ["FunctionPayloadEncoding", "cloudpickle_bytes"]
