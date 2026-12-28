from __future__ import annotations

import json
from collections.abc import Callable
from typing import Literal, cast

import pytest
from lazycloud.contracts.api import ErrorCode
from lazycloud.exceptions import ApiError

from lazycloud import Postgres, Secret
from tests.api_server import TEAM, FakeApi, json_reply
from tests.cli import invoke_cli
from tests.records import NOW

SECRET = f"{TEAM}/secrets/A_KEY"


def test_the_cli_reads_a_secrets_value_only_to_reveal_it(fake_api: FakeApi) -> None:
    record: dict[str, object] = {"name": "A_KEY", "created_at": NOW, "updated_at": NOW}
    fake_api.route("GET", SECRET)(lambda _: json_reply({**record, "used_by": []}))
    fake_api.route("GET", f"{SECRET}/value")(lambda _: json_reply({**record, "value": "hunter2"}))

    masked = invoke_cli("--json", "secret", "show", "A_KEY")
    assert masked.exit_code == 0, masked.output
    assert fake_api.calls("GET", f"{SECRET}/value") == []

    revealed = invoke_cli("--json", "secret", "show", "A_KEY", "--reveal")
    assert json.loads(revealed.stdout)["value"] == "hunter2"


def _set_too_large(value: str) -> None:
    Secret("A_KEY").set(value * 10_000)


def _name_a_credential(value: str) -> None:
    Postgres("orders").create_credential(f"{value} !", "read_only")


def _ask_for_access(value: str) -> None:
    Postgres("orders").create_credential("reports", cast("Literal['admin']", value))


@pytest.mark.parametrize("send", [_set_too_large, _name_a_credential, _ask_for_access])
def test_a_value_the_platform_never_accepts_is_refused_without_repeating_it(
    fake_api: FakeApi, send: Callable[[str], None]
) -> None:
    with pytest.raises(ApiError) as refused:
        send("hunter2")

    assert refused.value.code is ErrorCode.invalid_request
    assert "hunter2" not in str(refused.value)
    assert not [request for request in fake_api.requests if request.method != "GET"]
