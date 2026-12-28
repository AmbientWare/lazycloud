from __future__ import annotations

import httpx
import pytest
from lazycloud.agents import Agent
from lazycloud.exceptions import ImageBuildError

import lazycloud
from lazycloud import agents


def test_a_devbox_installs_the_agents_released_at_deploy(monkeypatch: pytest.MonkeyPatch) -> None:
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
    box = lazycloud.App("agents").devbox(
        "box",
        image=lazycloud.Image(),
        root_disk="10Gi",
        memory="2Gi",
        agents=[Agent.ClaudeCode],
    )
    assert requested == [], "defining a devbox reads nothing; containers import the app too"

    commands = [step.command or "" for step in box._definition.image._definition().steps or []]
    assert any("@anthropic-ai/claude-code@9.1.0" in command for command in commands), commands
    with pytest.raises(ImageBuildError, match="@openai/codex"):
        agents.agent_install_commands([Agent.Codex], lazycloud.Image()._architecture)
