from __future__ import annotations

from dataclasses import dataclass
from datetime import date, timedelta
from decimal import Decimal
from enum import Enum
from typing import Annotated, Any, Literal
from uuid import UUID, uuid4

import pytest
from lazycloud._invocation import prepare_arguments
from lazycloud._shared.arguments import QueryValue
from lazycloud._shared.callables import (
    argument_reader,
    prepare_callable_arguments,
    result_reader,
)
from lazycloud._shared.deployments import DeploymentKind
from lazycloud._shared.errors import InvalidInputError
from lazycloud._shared.serialization import to_json_value
from lazycloud.client_contracts import ClientContractError, build_client_contract
from lazycloud.clients.api import ApiClient
from lazycloud.session.task import Task
from pydantic import (
    BaseModel,
    BeforeValidator,
    ConfigDict,
    Field,
    HttpUrl,
    Json,
    SecretBytes,
    SecretStr,
    computed_field,
    field_serializer,
)
from pydantic.dataclasses import dataclass as pydantic_dataclass

from lazycloud import schema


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


class _Card(BaseModel):
    kind: Literal["card"] = Field("card", alias="type")
    expires: date


class _Transfer(BaseModel):
    kind: Literal["transfer"] = Field("transfer", alias="type")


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
    payment: Annotated[_Card | _Transfer, Field(discriminator="kind")]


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
        _Card(type="card", expires=date(2028, 1, 1)),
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
        "payment": {"type": "card", "expires": "2028-01-01"},
    }
    assert result_reader(place)(sent) == order
    assert prepare_callable_arguments(place, (sent,), {}) == ((order,), {})


@pytest.mark.parametrize(
    ("annotation", "values", "read"),
    [
        pytest.param(Annotated[str, BeforeValidator(str.strip)], ("123",), "123", id="validated"),
        pytest.param(Json[int], ("5",), 5, id="json-in-text"),
        pytest.param(Decimal, ("0.10000000000000000001",), Decimal("0.10000000000000000001")),
        pytest.param(tuple[int, str], ("1", "2"), (1, "2"), id="tuple"),
    ],
)
def test_a_query_value_is_read_as_the_type_its_parameter_declares(
    annotation: Any, values: tuple[str, ...], read: object
) -> None:
    assert argument_reader("given", annotation)(QueryValue(values)) == read


class _Totals(BaseModel):
    model_config = ConfigDict(extra="forbid")

    gross: int

    @computed_field
    @property
    def net(self) -> int:
        return self.gross - 1


@pydantic_dataclass(config=ConfigDict(extra="forbid"))
class _Report:
    weeks: list[_Totals]

    @computed_field(alias="weekCount")
    @property
    def week_count(self) -> int:
        return len(self.weeks)


def test_a_result_holds_its_computed_fields_and_is_still_its_type_here_and_as_an_argument() -> None:
    report = _Report([_Totals(gross=5)])

    def place(value: _Report) -> _Report:
        return value

    sent = to_json_value(place(report))
    contract = build_client_contract(place, kind=DeploymentKind.Function)

    assert sent == {"weeks": [{"gross": 5, "net": 4}], "weekCount": 1}
    assert contract.return_schema is not None
    assert contract.return_schema["required"] == ["weeks", "weekCount"]
    assert result_reader(place)(sent) == report
    assert prepare_callable_arguments(place, (sent,), {}) == ((report,), {})
    with pytest.raises(InvalidInputError, match=r"value\.weeks\.0\.other"):
        prepare_callable_arguments(place, ({"weeks": [{"gross": 5, "other": 1}]},), {})


class _Renamed(BaseModel):
    total: int = Field(serialization_alias="sum")


@pytest.mark.parametrize("annotation", [bytes, bytes | None, list[_Renamed]])
def test_a_type_that_would_not_survive_json_is_refused_before_deploy(annotation: Any) -> None:
    def work(value: Any) -> None: ...

    work.__annotations__ = {"value": annotation}

    with pytest.raises(ClientContractError, match="value"):
        build_client_contract(work, kind=DeploymentKind.Function)


def test_a_described_input_is_required_only_when_the_function_gives_it_no_default() -> None:
    def scale(text: Any, times: Any = 2, note: Any = None) -> None: ...

    inputs = schema.Schema({"text": schema.String(), "times": schema.Integer()})
    contract = build_client_contract(scale, kind=DeploymentKind.Function, inputs=inputs)

    assert [
        (item.name, item.json_schema.get("type"), item.required, item.default)
        for item in contract.parameters
    ] == [
        ("text", "string", True, None),
        ("times", "integer", False, 2),
        ("note", None, False, None),
    ]
    assert prepare_arguments(scale, ("a",), {}, inputs) == (("a", 2, None), {})
