from __future__ import annotations

import json
from typing import Any

import pytest
from lazycloud.values import decode_value, encode_value


def test_stored_values_are_json_and_a_value_json_cannot_hold_is_refused() -> None:
    values: list[Any] = [{"a": 1}, [1, 2, 3], "text", 42, 3.5, None, True, {"n": {"x": ["y"]}}]
    for value in values:
        encoded = encode_value(value)
        assert json.loads(encoded) == value
        assert decode_value(encoded) == value
    assert decode_value(encode_value((1, 2))) == [1, 2]
    assert decode_value(b"") is None

    for value in ({"blob": b"x"}, float("nan")):
        with pytest.raises((TypeError, ValueError)):
            encode_value(value)
