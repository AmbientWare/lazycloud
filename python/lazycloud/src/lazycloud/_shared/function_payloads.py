from __future__ import annotations

import io
import pickle
from typing import Any

import cloudpickle

from lazycloud._shared.enums import StringEnum


class FunctionPayloadEncoding(StringEnum):
    Json = "json"
    Cloudpickle = "cloudpickle"


def cloudpickle_bytes(value: Any) -> bytes:
    stream = io.BytesIO()
    pickle.Pickler.dump(cloudpickle.CloudPickler(stream), value)
    return stream.getvalue()


__all__ = ["FunctionPayloadEncoding", "cloudpickle_bytes"]
