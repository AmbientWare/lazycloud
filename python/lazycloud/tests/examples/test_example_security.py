from __future__ import annotations

import base64
import hashlib
import hmac
import json
import sys
import threading
import time
import traceback
import uuid
from collections.abc import Iterator
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

import pytest
from fastapi.testclient import TestClient

import lazycloud

sys.path.insert(0, str(Path(lazycloud.__file__).parent / "_examples" / "coding_agents" / "project"))
sys.path.insert(0, str(Path(lazycloud.__file__).parent / "_examples" / "image_studio" / "project"))
sys.path.insert(
    0, str(Path(lazycloud.__file__).parent / "_examples" / "lora_fine_tune" / "project")
)
sys.path.insert(0, str(Path(lazycloud.__file__).parent / "_examples" / "site_monitor" / "project"))
sys.path.insert(
    0, str(Path(lazycloud.__file__).parent / "_examples" / "video_highlights" / "project")
)

from coding_agents.github_events import signature_matches
from image_studio.auth import sign_path, signature_valid
from image_studio.gallery import image_path
from lora_sql.queries import QueryError, SchemaError, run_query
from lora_sql.resources import run_dir
from site_monitor.models import Watch, WatchRequest
from site_monitor.slack import SlackError, alert_message, post_alert
from video_highlights.manifest import HighlightManifest, HighlightRun
from video_highlights.media import VideoRejected, video_path
from video_highlights.receiver import SIGNING_KEY, api


def test_coding_agents_verifies_only_the_exact_body_under_the_shared_secret() -> None:
    secret, body = b"webhook-secret", b'{"action":"labeled"}'

    def signed(body: bytes, secret: bytes = secret) -> str:
        return "sha256=" + hmac.new(secret, body, hashlib.sha256).hexdigest()

    assert signature_matches(secret, body, signed(body))
    assert not signature_matches(secret, body + b" ", signed(body))
    assert not signature_matches(secret, body, signed(body, b"other-secret"))
    assert not signature_matches(secret, body, None)
    assert not signature_matches(secret, body, "sha256=é")


def test_image_studio_signed_urls_open_only_their_own_path_and_gallery_paths_only_task_ids(
    tmp_path: Path,
) -> None:
    key = "a-studio-key-for-tests"
    path = f"/api/jobs/{uuid.uuid4()}/images/0"
    url = sign_path(key, path, now=1000, ttl_seconds=60)
    query = dict(part.split("=") for part in url.split("?", 1)[1].split("&"))
    expires, signature = int(query["expires"]), query["signature"]

    def valid(path: str, now: float, key: str = key) -> bool:
        return signature_valid(key, path, expires=expires, signature=signature, now=now)

    assert valid(path, now=1060)
    assert not valid(path, now=1120)
    assert not valid(path.replace("images/0", "images/1"), now=1001)
    assert not valid(path, now=1001, key="another-studio-key")
    assert not signature_valid(key, path, expires=expires, signature="é", now=1001)

    for job_id in ("../models", "..", "not-a-task", "/etc/passwd"):
        with pytest.raises(ValueError):
            image_path(tmp_path, job_id, 0)


def test_lora_fine_tune_queries_cannot_reach_files_or_run_forever_and_runs_stay_in_their_directory(
    tmp_path: Path,
) -> None:
    sales = "CREATE TABLE sales (id INT, region TEXT, amount REAL);"
    attach = f"ATTACH DATABASE '{tmp_path / 'stolen.db'}' AS other;"
    with pytest.raises(SchemaError):
        run_query(attach + sales, "SELECT 1;")
    with pytest.raises(QueryError):
        run_query(sales, attach)
    assert not (tmp_path / "stolen.db").exists()

    endless = (
        "WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM n) SELECT max(x) FROM n;"
    )
    with pytest.raises(QueryError):
        run_query(sales, endless, seconds=0)

    for name in ("../base-model", "Sql", "", "a/b"):
        with pytest.raises(ValueError):
            run_dir(name)


@pytest.fixture
def refusing_slack() -> Iterator[str]:
    class Handler(BaseHTTPRequestHandler):
        def do_POST(self) -> None:
            self.rfile.read(int(self.headers["content-length"]))
            self.send_response(404)
            self.end_headers()

        def log_message(self, format: str, *args: object) -> None:
            pass

    server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    thread = threading.Thread(target=server.serve_forever, args=(0.01,))
    thread.start()
    try:
        yield f"http://127.0.0.1:{server.server_port}/services/T0/B0/hook-secret"
    finally:
        server.shutdown()
        thread.join()
        server.server_close()


def test_site_monitor_alerts_escape_page_text_and_errors_never_quote_the_webhook_url(
    refusing_slack: str,
) -> None:
    pricing = Watch.from_request(
        WatchRequest.model_validate({"url": "https://example.com/pricing", "label": "Pricing"})
    )
    message = alert_message(pricing, "Price is <!channel> & <https://evil.example|here>")
    assert "<!channel>" not in message["text"]
    assert "&lt;!channel&gt;" in message["text"]

    with pytest.raises(SlackError) as rejected:
        post_alert(refusing_slack, pricing, "Starter went from $10 to $12.")
    assert "hook-secret" not in "".join(traceback.format_exception(rejected.value))


def test_video_highlights_rejects_forged_altered_and_replayed_callbacks_and_keys_outside_the_bucket(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    key = "whsec_test-signing-key"
    run = HighlightRun(
        manifest_url="https://artifacts.example/manifest.json",
        manifest=HighlightManifest(
            video_key="talks/keynote.mp4",
            duration_seconds=300.0,
            language="en",
            model="gpt-6.1-sol",
            summary="A talk.",
            chapters=[],
            clips=[],
            failed_highlights=[],
        ),
    )
    event: dict[str, object] = {
        "task_id": "4b4d3a52-1f7e-4c55-9d38-0f0f3b4c1a10",
        "root_task_id": "4b4d3a52-1f7e-4c55-9d38-0f0f3b4c1a10",
        "status": "succeeded",
        "attempt_number": 1,
        "max_attempts": 1,
        "retry_scheduled": False,
        "data": {"encoding": "json", "value": run.model_dump(mode="json")},
        "error": None,
        "finished_at": "2026-10-09T12:00:00Z",
    }
    body = json.dumps(event, separators=(",", ":"), sort_keys=True).encode()

    def signed(body: bytes, key: str = key, age_seconds: int = 0) -> dict[str, str]:
        timestamp = str(int(time.time()) - age_seconds)
        message = base64.b64encode(body) + b":" + timestamp.encode()
        return {
            "Content-Type": "application/json",
            "X-Task-Signature": hmac.new(key.encode(), message, hashlib.sha256).hexdigest(),
            "X-Task-Timestamp": timestamp,
        }

    monkeypatch.setenv(SIGNING_KEY, key)
    receiver = TestClient(api)
    assert receiver.post("/video-highlights", content=body, headers=signed(body)).status_code == 204
    for content, headers in (
        (body, signed(body, key="whsec_someone-else")),
        (body.replace(b"keynote", b"keynoteX"), signed(body)),
        (body, signed(body, age_seconds=3600)),
    ):
        response = receiver.post("/video-highlights", content=content, headers=headers)
        assert response.status_code == 401

    root = Path("/videos")
    assert video_path(root, "talks/2026/keynote.MP4") == root / "talks/2026/keynote.MP4"
    for outside in ("/etc/passwd.mp4", "talks/../../secrets.mp4"):
        with pytest.raises(VideoRejected):
            video_path(root, outside)
