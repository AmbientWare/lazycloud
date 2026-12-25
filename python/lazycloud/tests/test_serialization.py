from __future__ import annotations

from dataclasses import dataclass
from datetime import date, timedelta
from enum import Enum
from typing import Any
from uuid import UUID, uuid4

import pytest
from lazycloud._shared.callables import prepare_callable_arguments, result_reader
from lazycloud._shared.deployments import DeploymentKind
from lazycloud._shared.serialization import to_json_value
from lazycloud.client_contracts import ClientContractError, build_client_contract
from lazycloud.clients.api import ApiClient
from lazycloud.session.task import Task
from pydantic import (
    BaseModel,
    ConfigDict,
    Field,
    HttpUrl,
    SecretBytes,
    SecretStr,
    field_serializer,
)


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
        pytest.param(
            Task("task", "workspace", ApiClient("https://example.com", token=uuid4().hex)),
            TypeError,
            id="task-with-its-token",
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
    model_config = ConfigDict(strict=True)

    unit_price: int = Field(alias="unitPrice")
    shipped: date


@dataclass
class _Order:
    id: UUID
    due: date
    region: _Region
    tags: set[str]
    stock: dict[int, tuple[str, int]]
    lines: list[_Line]
    page: HttpUrl
    wait: timedelta


def test_a_value_keeps_its_type_through_json() -> None:
    order = _Order(
        UUID(int=7),
        date(2027, 1, 1),
        _Region.East,
        {"new"},
        {3: ("box", 4)},
        [_Line(unitPrice=5, shipped=date(2027, 1, 2))],
        HttpUrl("https://example.com/order"),
        timedelta(hours=2),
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
        "lines": [{"unitPrice": 5, "shipped": "2027-01-02"}],
        "page": "https://example.com/order",
        "wait": "PT2H",
    }
    assert result_reader(place)(sent) == order
    assert prepare_callable_arguments(place, (sent,), {}) == ((order,), {})


class _Renamed(BaseModel):
    total: int = Field(serialization_alias="sum")


@pytest.mark.parametrize("annotation", [bytes, bytes | None, list[_Renamed]])
def test_a_type_that_would_not_survive_json_is_refused_before_deploy(annotation: Any) -> None:
    def work(value: Any) -> None: ...

    work.__annotations__ = {"value": annotation}

    with pytest.raises(ClientContractError):
        build_client_contract(work, kind=DeploymentKind.Function)
