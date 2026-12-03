from __future__ import annotations

import io
import json
import sys

import pytest
from lazycloud.cli.components.errors import ClientError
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
            "github_login": "dev",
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


def test_workspace_create_and_rename_keep_the_profile_selected(api: FakeApi) -> None:
    _Workspaces(api, "default")
    _profile(api, "default")

    created = invoke_cli("--json", "workspace", "create", "review")
    assert created.exit_code == 0, created.output
    assert json.loads(created.stdout)["name"] == "review"
    assert get_profile(apply_env=False).workspace == "review"
    (create,) = api.calls("POST", "/v1/workspaces")
    assert create.json() == {"name": "review"}

    renamed = invoke_cli("--json", "workspace", "rename", "renamed")
    assert renamed.exit_code == 0, renamed.output
    assert json.loads(renamed.stdout)["name"] == "renamed"
    assert get_profile(apply_env=False).workspace == "renamed"
    (rename,) = api.calls("PATCH", "/v1/workspaces/review")
    assert rename.json() == {"name": "renamed"}

    listed = invoke_cli("--json", "workspace", "list")
    assert [w["name"] for w in json.loads(listed.stdout)["workspaces"]] == ["default", "renamed"]


def test_workspace_create_in_a_cloud_names_the_cloud(api: FakeApi) -> None:
    _Workspaces(api, "default")
    _profile(api, "default")

    created = invoke_cli("--json", "workspace", "create", "review", "--cloud", "aws")
    assert created.exit_code == 0, created.output
    (request,) = api.calls("POST", "/v1/workspaces")
    assert request.json() == {"name": "review", "cloud": "aws"}

    refused = invoke_cli("workspace", "create", "other", "--cloud", "gcp")
    assert isinstance(refused.exception, ClientError)
    assert "unsupported cloud 'gcp'; connected clouds: aws" in str(refused.exception)
    assert len(api.calls("POST", "/v1/workspaces")) == 1


def test_workspace_use_selects_only_an_accessible_workspace(api: FakeApi) -> None:
    _Workspaces(api, "default", "team")
    _profile(api, "default")

    selected = invoke_cli("--json", "workspace", "use", "team")
    assert selected.exit_code == 0, selected.output
    assert json.loads(selected.stdout)["current"] is True
    assert get_profile(apply_env=False).workspace == "team"

    missing = invoke_cli("--json", "workspace", "use", "missing")
    assert missing.exit_code == 1
    assert get_profile(apply_env=False).workspace == "team"


def test_workspace_delete_requires_the_exact_name_and_selects_a_fallback(
    api: FakeApi, monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    _Workspaces(api, "default", "review")
    _profile(api, "review")

    monkeypatch.setattr(sys, "stdin", _Terminal("wrong\n"))
    with pytest.raises(SystemExit) as refused:
        start(["workspace", "delete", "review"])
    assert refused.value.code == 1
    assert "confirmation did not match" in capsys.readouterr().err
    assert not api.calls("DELETE", "/v1/workspaces/review")

    deleted = invoke_cli("--json", "workspace", "delete", "review", "--yes")
    assert deleted.exit_code == 0, deleted.output
    assert json.loads(deleted.stdout) == {
        "current": "default",
        "deleted": True,
        "name": "review",
        "state": "deleting",
    }
    assert len(api.calls("DELETE", "/v1/workspaces/review")) == 1
    assert get_profile(apply_env=False).workspace == "default"


def test_workspace_create_refuses_an_environment_owned_selection(
    api: FakeApi, monkeypatch: pytest.MonkeyPatch
) -> None:
    _Workspaces(api, "default")
    _profile(api, "default")
    monkeypatch.setenv("LAZYCLOUD_WORKSPACE", "environment")

    result = invoke_cli("--json", "workspace", "create", "review")

    assert result.exit_code == 1
    assert not api.calls("POST", "/v1/workspaces")
