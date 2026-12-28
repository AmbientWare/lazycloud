from __future__ import annotations

from pathlib import Path

import httpx
import pytest
from lazycloud.agents import Agent
from lazycloud.exceptions import ImageBuildError

import lazycloud
from lazycloud import agents
from tests.api_server import TEAM, FakeApi, serve_deployment


def test_a_devbox_installs_the_agents_released_at_deploy(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi
) -> None:
    released = {"@anthropic-ai/claude-code": "9.1.0"}
    requested: list[str] = []

    def get(url: str, **_: object) -> httpx.Response:
        requested.append(url)
        package = url.removeprefix("https://registry.npmjs.org/").removesuffix("/latest")
        version = released.get(package.replace("%2F", "/"))
        request = httpx.Request("GET", url)
        if version is None:
            return httpx.Response(404, json="Not Found", request=request)
        return httpx.Response(200, json={"version": version}, request=request)

    monkeypatch.setattr("httpx.get", get)
    monkeypatch.setattr(agents, "latest_version", agents.latest_version.__wrapped__)
    monkeypatch.chdir(tmp_path)
    serve_deployment(fake_api, set())
    app = lazycloud.App("agents")
    box = app.devbox("box", root_disk="10Gi", memory="2Gi", agents=[Agent.claude])
    assert requested == [], "defining a devbox reads nothing; containers import the app too"

    box.deploy()

    (image,) = fake_api.calls("POST", f"{TEAM}/images/resolve")
    commands = [step["command"] for step in image.json()["steps"]]
    assert any("@anthropic-ai/claude-code@9.1.0" in command for command in commands), commands
    with pytest.raises(ImageBuildError, match="@openai/codex"):
        app.devbox("other", root_disk="10Gi", memory="2Gi", agents=[Agent.codex]).deploy()
