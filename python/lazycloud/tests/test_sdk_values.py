from __future__ import annotations

import json
from typing import Any

from lazycloud.values import decode_value, encode_value


def test_stored_values_round_trip_as_json_when_json_safe_and_pickle_otherwise() -> None:
    json_safe: list[Any] = [{"a": 1}, [1, 2, 3], "text", 42, 3.5, None, True, {"n": {"x": ["y"]}}]
    for value in json_safe:
        encoded = encode_value(value)
        assert decode_value(encoded) == value
        if encoded:
            assert json.loads(encoded) == value

    python_only: list[Any] = [(1, 2), {1: 2}, {"blob": b"x"}, {"mixed": (1, "a")}]
    for value in python_only:
        assert decode_value(encode_value(value)) == value

    assert decode_value(b"") is None
