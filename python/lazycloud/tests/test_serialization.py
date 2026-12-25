from __future__ import annotations

from dataclasses import dataclass
from datetime import date
from enum import Enum
from uuid import UUID, uuid4

import pytest
from lazycloud._shared.callables import result_reader
from lazycloud._shared.serialization import to_json_value
from pydantic import BaseModel, Field, SecretBytes, SecretStr, field_serializer


class _SecretSerializerPayload(BaseModel):
    credential: SecretStr

    @field_serializer("credential")
    def serialize_credential(self, value: SecretStr) -> str:
        return value.get_secret_value()


class _UnsupportedValue:
    def __repr__(self) -> str:
        raise AssertionError("unsupported values must not reach repr")


def _recursive() -> list[object]:
    value: list[object] = []
    value.append(value)
    return value


@pytest.mark.parametrize(
    ("value", "error"),
    [
        pytest.param({"value": float("nan")}, ValueError, id="nan"),
        pytest.param([float("inf"), float("-inf")], ValueError, id="infinite"),
        pytest.param({1: "a", "1": "b"}, ValueError, id="same-key"),
        pytest.param(b"file", TypeError, id="bytes"),
        pytest.param(SecretStr(uuid4().hex), ValueError, id="secret-str"),
        pytest.param(SecretBytes(uuid4().bytes), ValueError, id="secret-bytes"),
        pytest.param({"nested": [SecretStr(uuid4().hex)]}, ValueError, id="nested-secret"),
        pytest.param(
            _SecretSerializerPayload(credential=SecretStr(uuid4().hex)),
            ValueError,
            id="serialized-secret",
        ),
        pytest.param(_UnsupportedValue(), TypeError, id="unsupported"),
        pytest.param(_recursive(), ValueError, id="recursive"),
    ],
)
def test_to_json_value_rejects_unsafe_or_unsupported_values(
    value: object, error: type[Exception]
) -> None:
    with pytest.raises(error):
        to_json_value(value)


class _Region(Enum):
    East = "east"


class _Line(BaseModel):
    unit_price: int = Field(alias="unitPrice")


@dataclass
class _Order:
    id: UUID
    due: date
    region: _Region
    tags: set[str]
    stock: dict[int, tuple[str, int]]
    lines: list[_Line]


def test_a_value_keeps_its_type_through_json() -> None:
    order = _Order(
        UUID(int=7), date(2027, 1, 1), _Region.East, {"new"}, {3: ("box", 4)}, [_Line(unitPrice=5)]
    )

    def place(value: _Order) -> _Order:
        return value

    sent = to_json_value(place(order))

    assert sent == {
        "id": "00000000-0000-0000-0000-000000000007",
        "due": "2027-01-01",
        "region": "east",
        "tags": ["new"],
        "stock": {"3": ["box", 4]},
        "lines": [{"unitPrice": 5}],
    }
    assert result_reader(place)(sent) == order
