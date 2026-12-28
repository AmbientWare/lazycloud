from __future__ import annotations

import io
import sys

import pytest
from lazycloud.cli.main import start
from lazycloud.config import ClientProfile, get_profile, set_profile
from pydantic import SecretStr

from tests.api_server import (
    TOKEN,
    ApiRequest,
    FakeApi,
    Reply,
    error_reply,
    json_reply,
)
from tests.cli import invoke_cli
from tests.records import record_id


class _Terminal(io.StringIO):
    def isatty(self) -> bool:
        return True


class _Workspaces:
    def __init__(self, api: FakeApi, *names: str) -> None:
        self.items: dict[str, dict[str, object]] = {}
        for name in names:
            self._add(name)
        api.route("GET", "/v1/me")(self.me)
        api.route("GET", "/v1/workspaces/([a-z0-9-]+)")(self.get)
        api.route("POST", "/v1/workspaces")(self.create)
        api.route("PATCH", "/v1/workspaces/([a-z0-9-]+)")(self.rename)
        api.route("DELETE", "/v1/workspaces/([a-z0-9-]+)")(self.delete)

    def _add(self, name: str) -> dict[str, object]:
        item: dict[str, object] = {
            "id": record_id(len(self.items)),
            "name": name,
            "state": "active",
            "role": "owner",
            "created_at": "2026-09-01T00:00:00Z",
            "deletable": True,
        }
        self.items[name] = item
        return item

    def me(self, request: ApiRequest) -> Reply:
        assert request.headers["authorization"] == f"Bearer {TOKEN}"
        user: dict[str, object] = {
            "id": "0192f0a0-0000-7000-8000-ffffffffffff",
            "email": "dev@example.com",
            "display_name": "Dev",
            "avatar_url": "",
            "is_admin": False,
            "status": "active",
            "created_at": "2026-09-01T00:00:00Z",
        }
        workspaces = sorted(self.items.values(), key=lambda w: str(w["name"]))
        return json_reply({"user": user, "workspaces": workspaces})

    def get(self, request: ApiRequest) -> Reply:
        item = self.items.get(request.path.rsplit("/", 1)[1])
        if item is None:
            return error_reply("forbidden", "the token cannot reach this workspace", 403)
        return json_reply(item)

    def create(self, request: ApiRequest) -> Reply:
        return json_reply(self._add(request.json()["name"]), 201)

    def rename(self, request: ApiRequest) -> Reply:
        old = request.path.rsplit("/", 1)[1]
        if old not in self.items:
            return error_reply("forbidden", "the token cannot reach this workspace", 403)
        item = self.items.pop(old)
        item["name"] = request.json()["name"]
        self.items[str(item["name"])] = item
        return json_reply(item)

    def delete(self, request: ApiRequest) -> Reply:
        item = self.items[request.path.rsplit("/", 1)[1]]
        item["state"] = "deleting"
        return json_reply(item, 202)


@pytest.fixture
def api(fake_api: FakeApi, monkeypatch: pytest.MonkeyPatch) -> FakeApi:
    for name in ("LAZYCLOUD_ENDPOINT", "LAZYCLOUD_TOKEN", "LAZYCLOUD_WORKSPACE"):
        monkeypatch.delenv(name)
    return fake_api


def _profile(api: FakeApi, workspace: str) -> None:
    set_profile(ClientProfile(endpoint=api.url, workspace=workspace, token=SecretStr(TOKEN)))


def test_workspace_commands_leave_the_profile_on_a_workspace_the_token_can_reach(
    api: FakeApi, monkeypatch: pytest.MonkeyPatch
) -> None:
    _Workspaces(api, "default", "team")
    _profile(api, "default")

    def selected() -> str:
        return get_profile(apply_env=False).workspace

    assert invoke_cli("--json", "workspace", "use", "team").exit_code == 0
    assert selected() == "team"
    assert invoke_cli("--json", "workspace", "use", "missing").exit_code == 1
    assert selected() == "team"

    created = invoke_cli("--json", "workspace", "create", "review", "--cloud", "aws")
    assert created.exit_code == 0, created.output
    assert api.calls("POST", "/v1/workspaces")[0].json() == {"name": "review", "cloud": "aws"}
    assert selected() == "review"

    renamed = invoke_cli("--json", "workspace", "rename", "review", "renamed")
    assert renamed.exit_code == 0, renamed.output
    assert api.calls("PATCH", "/v1/workspaces/review")[0].json() == {"name": "renamed"}
    assert selected() == "renamed"

    monkeypatch.setattr(sys, "stdin", _Terminal("wrong\n"))
    with pytest.raises(SystemExit) as refused:
        start(["workspace", "delete", "renamed"])
    assert refused.value.code == 1
    assert not api.calls("DELETE", "/v1/workspaces/renamed")

    deleted = invoke_cli("--json", "workspace", "delete", "renamed", "--yes")
    assert deleted.exit_code == 0, deleted.output
    assert len(api.calls("DELETE", "/v1/workspaces/renamed")) == 1
    assert selected() == "default"

    monkeypatch.setenv("LAZYCLOUD_WORKSPACE", "team")
    by_environment = invoke_cli("--json", "workspace", "rename", "team", "crew")
    assert by_environment.exit_code == 0, by_environment.output
    assert api.calls("PATCH", "/v1/workspaces/team")[0].json() == {"name": "crew"}
    assert selected() == "default"

    monkeypatch.setenv("LAZYCLOUD_WORKSPACE", "environment")
    assert invoke_cli("--json", "workspace", "create", "other").exit_code == 1
    assert len(api.calls("POST", "/v1/workspaces")) == 1
