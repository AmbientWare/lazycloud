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

"""
PREVIEW_ID = record_id(7)


def test_a_second_interrupt_does_not_end_serve_before_its_preview_stopped(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, fake_api: FakeApi
) -> None:
    storefront = import_project(tmp_path, monkeypatch, "storefront", STOREFRONT)
    serve_deployment(fake_api, set())
    preview: dict[str, object] = {
        "id": PREVIEW_ID,
        "app": "storefront",
        "name": "hello",
        "kind": "endpoint",
        "state": "ready",
        "url": "https://preview.example.test/hello",
        "created_at": NOW,
    }

    def interrupted(_: ApiRequest) -> Reply:
        press_ctrl_c()
        return json_reply(preview)

    fake_api.route("POST", f"{TEAM}/apps/storefront/previews")(lambda _: json_reply(preview, 201))
    fake_api.route("GET", f"{TEAM}/previews/{PREVIEW_ID}/output")(interrupted)
    fake_api.route("GET", f"{TEAM}/previews/{PREVIEW_ID}")(lambda _: json_reply(preview))
    fake_api.route("DELETE", f"{TEAM}/previews/{PREVIEW_ID}")(interrupted)

    storefront.hello.serve()

    assert len(fake_api.calls("DELETE", f"{TEAM}/previews/{PREVIEW_ID}")) == 1
