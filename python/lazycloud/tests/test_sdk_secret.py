from __future__ import annotations

import json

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
