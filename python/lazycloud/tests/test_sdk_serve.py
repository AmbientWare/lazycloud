from __future__ import annotations

from pathlib import Path

import pytest

from tests.api_server import (
    TEAM,
    ApiRequest,
    FakeApi,
    Reply,
    json_reply,
    press_ctrl_c,
    serve_deployment,
)
from tests.project import import_project
from tests.records import NOW, record_id

pytestmark = pytest.mark.usefixtures("isolated_imports")

STOREFRONT = """\
import lazycloud

app = lazycloud.App("storefront")


@app.endpoint(name="hello", route="/hello", methods=["GET"])
def hello() -> dict:
    return {}


@app.endpoint(name="count", route="/count")
def count(text: str) -> dict:
    return {}
"""
PREVIEW_ID = record_id(7)


def _preview(endpoint: str, url: str) -> dict[str, object]:
    return {
        "id": PREVIEW_ID,
        "app": "storefront",
        "name": endpoint,
        "kind": "endpoint",
        "state": "ready",
        "url": url,
        "created_at": NOW,
    }


@pytest.mark.parametrize(
    ("endpoint", "method", "sends_a_body"),
    [("hello", "GET", False), ("count", "POST", True)],
)
def test_serve_prints_a_command_the_endpoint_accepts(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    fake_api: FakeApi,
    capsys: pytest.CaptureFixture[str],
    endpoint: str,
    method: str,
    sends_a_body: bool,
) -> None:
    storefront = import_project(tmp_path, monkeypatch, "storefront", STOREFRONT)
    serve_deployment(fake_api, set())
    url = f"https://preview.example.test/{endpoint}"
    preview = _preview(endpoint, url)
    fake_api.route("POST", f"{TEAM}/apps/storefront/previews")(lambda _: json_reply(preview, 201))
    fake_api.route("GET", f"{TEAM}/previews/{PREVIEW_ID}/output")(lambda _: (200, {}, b""))
    fake_api.route("GET", f"{TEAM}/previews/{PREVIEW_ID}")(
        lambda _: json_reply({**preview, "state": "stopped"})
    )

    getattr(storefront, endpoint).serve()

    printed = capsys.readouterr()
    command = printed.out + printed.err
    assert f"curl -X {method} '{url}'" in command
    assert ("-d '{}'" in command) is sends_a_body


def test_a_second_interrupt_does_not_end_serve_before_its_preview_stopped(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi
) -> None:
    storefront = import_project(tmp_path, monkeypatch, "storefront", STOREFRONT)
    serve_deployment(fake_api, set())
    preview = _preview("hello", "https://preview.example.test/hello")

    def interrupted(_: ApiRequest) -> Reply:
        press_ctrl_c()
        return json_reply(preview)

    fake_api.route("POST", f"{TEAM}/apps/storefront/previews")(lambda _: json_reply(preview, 201))
    fake_api.route("GET", f"{TEAM}/previews/{PREVIEW_ID}/output")(interrupted)
    fake_api.route("GET", f"{TEAM}/previews/{PREVIEW_ID}")(lambda _: json_reply(preview))
    fake_api.route("DELETE", f"{TEAM}/previews/{PREVIEW_ID}")(interrupted)

    storefront.hello.serve()

    assert len(fake_api.calls("DELETE", f"{TEAM}/previews/{PREVIEW_ID}")) == 1
