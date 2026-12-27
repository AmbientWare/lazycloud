from __future__ import annotations

import pytest
from lazycloud.values import decode_value, encode_value


def test_a_stored_tuple_is_read_as_a_list_and_bytes_are_refused() -> None:
    assert decode_value(encode_value((1, 2))) == [1, 2]
    with pytest.raises(TypeError):
        encode_value({"blob": b"x"})
