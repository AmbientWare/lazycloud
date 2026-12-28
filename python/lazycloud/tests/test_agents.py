from __future__ import annotations

import re
from datetime import UTC, datetime, timedelta
from pathlib import Path

import httpx
import pytest
from lazycloud.agents import Agent
from lazycloud.exceptions import ImageBuildError

import lazycloud
from lazycloud import agents
from tests.api_server import TEAM, FakeApi, serve_deployment


def test_a_devbox_installs_the_newest_agent_releases_that_are_complete(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi
) -> None:
    now = datetime.now(UTC)
    published = {
        "9.9.0": now - timedelta(days=30),
        "9.10.0": now - timedelta(days=20),
        "9.9.1": now - timedelta(days=10),
        "9.11.0-beta.1": now - timedelta(days=9),
        "9.11.0": now - timedelta(minutes=5),
        "10.0.0": now - timedelta(days=8),
    }
    listing: dict[str, object] = {
        "dist-tags": {"latest": "9.11.0"},
        "versions": {version: {} for version in published},
        "time": {version: at.isoformat() for version, at in published.items()},
    }
    requested: list[str] = []

    def get(url: str, **_: object) -> httpx.Response:
        requested.append(url)
        request = httpx.Request("GET", url)
        if not url.endswith("claude-code"):
            return httpx.Response(404, json="Not Found", request=request)
        return httpx.Response(200, json=listing, request=request)

    monkeypatch.setattr("httpx.get", get)
    monkeypatch.setattr(agents, "settled_release", agents.settled_release.__wrapped__)
    monkeypatch.chdir(tmp_path)
    serve_deployment(fake_api, set())
    app = lazycloud.App("agents")
    box = app.devbox("box", root_disk="10Gi", memory="2Gi", agents=[Agent.claude])
    assert requested == [], "defining a devbox reads nothing; containers import the app too"

    box.deploy()

    (image,) = fake_api.calls("POST", f"{TEAM}/images/resolve")
    commands = [step["command"] for step in image.json()["steps"]]
    install = next(command for command in commands if "@anthropic-ai/claude-code" in command)
    assert "@anthropic-ai/claude-code@9.10.0" in install
    moments = [datetime.fromisoformat(at) for at in re.findall(r"--before=(\S+)", install)]
    assert moments, install
    assert all(published["9.10.0"] < moment < now for moment in moments), install
    with pytest.raises(ImageBuildError, match="@openai/codex"):
        app.devbox("other", root_disk="10Gi", memory="2Gi", agents=[Agent.codex]).deploy()
