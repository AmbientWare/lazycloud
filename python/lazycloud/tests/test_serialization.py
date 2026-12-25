from __future__ import annotations

from uuid import uuid4

import pytest
from lazycloud._shared.serialization import to_json_value
from pydantic import BaseModel, SecretBytes, SecretStr, field_serializer


class _SecretSerializerPayload(BaseModel):
    credential: SecretStr

    @field_serializer("credential")
    def serialize_credential(self, value: SecretStr) -> str:
        return value.get_secret_value()


class _IntegerKeyPayload(BaseModel):
    attributes: dict[int, str]


class _SetPayload(BaseModel):
    values: set[str]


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
        pytest.param({"item"}, ValueError, id="set"),
        pytest.param(frozenset({"item"}), ValueError, id="frozenset"),
        pytest.param({1: "value"}, ValueError, id="integer-key"),
        pytest.param(_IntegerKeyPayload(attributes={1: "value"}), ValueError, id="model-key"),
        pytest.param(_SetPayload(values={"value"}), ValueError, id="model-set"),
        pytest.param(SecretStr(uuid4().hex), ValueError, id="secret-str"),
        pytest.param(SecretBytes(uuid4().bytes), ValueError, id="secret-bytes"),
        pytest.param({"nested": [SecretStr(uuid4().hex)]}, ValueError, id="nested-secret"),
        pytest.param(
            _SecretSerializerPayload(credential=SecretStr(uuid4().hex)),
            ValueError,
            id="serialized-secret",
        ),
        pytest.param(_UnsupportedValue(), ValueError, id="unsupported"),
        pytest.param(_recursive(), ValueError, id="recursive"),
    ],
)
def test_to_json_value_rejects_unsafe_or_unsupported_values(
    value: object, error: type[Exception]
) -> None:
    with pytest.raises(error):
        to_json_value(value)
