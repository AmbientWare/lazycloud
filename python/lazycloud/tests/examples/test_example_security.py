from __future__ import annotations

import base64
import csv
import hashlib
import hmac
import io
import json
import sys
import threading
import time
import traceback
import uuid
from collections.abc import Iterator
from datetime import UTC, datetime
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

import pytest
from fastapi.testclient import TestClient

import lazycloud

sys.path.insert(0, str(Path(lazycloud.__file__).parent / "_examples" / "coding_agents" / "project"))
sys.path.insert(0, str(Path(lazycloud.__file__).parent / "_examples" / "company_site" / "project"))
sys.path.insert(0, str(Path(lazycloud.__file__).parent / "_examples" / "image_studio" / "project"))
sys.path.insert(
    0, str(Path(lazycloud.__file__).parent / "_examples" / "invoice_reader" / "project")
)
sys.path.insert(
    0, str(Path(lazycloud.__file__).parent / "_examples" / "lora_fine_tune" / "project")
)
sys.path.insert(
    0, str(Path(lazycloud.__file__).parent / "_examples" / "purchase_approvals" / "project")
)
sys.path.insert(
    0, str(Path(lazycloud.__file__).parent / "_examples" / "revenue_dashboard" / "project")
)
sys.path.insert(
    0, str(Path(lazycloud.__file__).parent / "_examples" / "video_highlights" / "project")
)
sys.path.insert(
    0, str(Path(lazycloud.__file__).parent / "_examples" / "weekly_reports" / "project")
)

from coding_agents.github_events import signature_matches
from company_site.waitlist import JoinRequest, signup_id
from image_studio.auth import sign_path, signature_valid
from image_studio.gallery import image_path
from invoice_reader.export import rows_csv
from invoice_reader.models import Invoice, InvoiceRow, review_reason
from lora_sql.queries import QueryError, SchemaError, run_query
from lora_sql.resources import run_dir
from purchase_approvals.access import AccessKeys, Person, Role, identify
from purchase_approvals.models import (
    AlreadyDecided,
    InvalidSubmission,
    NotAllowed,
    PurchaseRequest,
    Verdict,
    parse_dollars,
)
from purchase_approvals.slack import SlackError, decision_message, post_decision
from revenue_dashboard.auth import new_session, session_valid
from revenue_dashboard.models import Transaction
from revenue_dashboard.totals import daily_totals
from video_highlights.manifest import HighlightManifest, HighlightRun
from video_highlights.media import VideoRejected, video_path
from video_highlights.receiver import SIGNING_KEY, api
from weekly_reports.commentary import unsupported_numbers
from weekly_reports.delivery import DeliveryError, send_once
from weekly_reports.models import Channel, Report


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


def test_purchase_approvals_only_an_approver_decides_once_and_amounts_are_exact_cents(
    refusing_slack: str,
) -> None:
    keys = AccessKeys(team="team-key-for-tests", approver="approver-key-for-tests")

    def signed_in(name: str, password: str) -> Person | None:
        return identify("Basic " + base64.b64encode(f"{name}:{password}".encode()).decode(), keys)

    assert signed_in("Ana", keys.team) == Person("Ana", Role.REQUESTER)
    assert signed_in("Ana", "a-guess") is None
    approver = signed_in("Sam", keys.approver)
    assert approver is not None
    assert approver.role is Role.APPROVER

    now = datetime(2026, 3, 2, 9, tzinfo=UTC)
    request = PurchaseRequest(
        id="r1",
        item="<!channel> laptops",
        amount_cents=parse_dollars("$7,200.5"),
        reason="Design team & <https://evil.example|here>",
        requested_by="Ana",
        submitted_at=now,
    )
    assert request.amount_cents == 720_050
    for malformed in ("12.345", "1,00", "-5", "ten"):
        with pytest.raises(InvalidSubmission):
            parse_dollars(malformed)

    with pytest.raises(NotAllowed):
        request.decide(Verdict.APPROVE, Person("Ana", Role.REQUESTER), now)
    approved = request.decide(Verdict.APPROVE, approver, now)
    with pytest.raises(AlreadyDecided):
        approved.decide(Verdict.REJECT, approver, now)

    text = decision_message(approved)["text"]
    assert "<!channel>" not in text
    assert "<https://evil.example" not in text
    with pytest.raises(SlackError) as rejected:
        post_decision(refusing_slack, approved)
    assert "hook-secret" not in "".join(traceback.format_exception(rejected.value))


def test_revenue_dashboard_sessions_end_and_refunds_lower_revenue_in_their_own_currency() -> None:
    key, now = "a-dashboard-key-for-tests", 1_800_000_000.0
    session = new_session(key, now=now)
    expires, _, signature = session.partition(".")
    assert session_valid(key, session, now=now)
    assert not session_valid(key, session, now=float(expires))
    assert not session_valid("another-dashboard-key", session, now=now)
    assert not session_valid(key, f"{int(expires) + 3600}.{signature}", now=now)
    assert not session_valid(key, None, now=now)

    day = datetime(2026, 3, 2, 12, tzinfo=UTC)

    def moved(kind: str, amount: int, currency: str) -> Transaction:
        return Transaction(
            id=f"{kind}{amount}{currency}",
            type=kind,
            amount=amount,
            currency=currency,
            created=day,
        )

    (totals,) = daily_totals(
        [
            moved("charge", 5_000, "usd"),
            moved("refund", -1_200, "usd"),
            moved("charge", 900, "eur"),
            moved("stripe_fee", -175, "usd"),
            moved("payout", -3_000, "usd"),
        ],
        day.date(),
        day.date(),
    )
    assert totals.by_currency["usd"].net_cents == 3_800
    assert totals.by_currency["eur"].net_cents == 900


def test_weekly_reports_a_retry_sends_only_what_failed_and_made_up_figures_are_caught() -> None:
    report = Report.model_validate(
        {
            "figures": {
                "week": {"start": "2026-02-23", "end": "2026-03-01"},
                "totals": {"orders": 40, "revenue_cents": 481_000, "customers": 31, "refunds": 2},
                "previous": {
                    "orders": 35,
                    "revenue_cents": 429_000,
                    "customers": 30,
                    "refunds": 1,
                },
                "top_products": [],
            },
            "commentary": "Orders rose to 40.",
        }
    )
    runs: dict[str, object] = {}
    builds: list[int] = []
    sent: list[Channel] = []
    slack_is_down = True

    def build() -> Report:
        builds.append(1)
        return report

    def email(_: Report) -> None:
        sent.append(Channel.EMAIL)

    def slack(_: Report) -> None:
        if slack_is_down:
            raise DeliveryError("Slack answered 503")
        sent.append(Channel.SLACK)

    senders = {Channel.EMAIL: email, Channel.SLACK: slack}
    with pytest.raises(DeliveryError):
        send_once("task-1", runs, build=build, senders=senders)
    slack_is_down = False
    record = send_once("task-1", runs, build=build, senders=senders)
    send_once("task-1", runs, build=build, senders=senders)

    assert sent == [Channel.EMAIL, Channel.SLACK]
    assert len(builds) == 1
    assert record.delivered == [Channel.EMAIL, Channel.SLACK]

    figures = "Orders 40 35\nRevenue $4,810.00 $4,290.00"
    assert unsupported_numbers("Revenue reached $4,810.00 on 40 orders.", figures) == []
    assert unsupported_numbers("Revenue grew 12% to about $4,800.", figures) == ["12", "4,800"]


def test_invoice_reader_flags_totals_that_do_not_add_up_and_csv_cells_never_run_as_formulas() -> (
    None
):
    invoice = Invoice.model_validate(
        {
            "vendor": '=HYPERLINK("https://evil.example","Acme")',
            "invoice_number": "+1-555",
            "invoice_date": "2026-03-01",
            "due_date": None,
            "currency": "USD",
            "total_minor": 128_400,
            "line_items": [
                {"description": "Paper", "amount_minor": 100_000},
                {"description": "Toner", "amount_minor": 28_400},
            ],
        }
    )
    assert review_reason(invoice) is None
    short = invoice.model_copy(update={"total_minor": 128_500})
    assert review_reason(short) is not None
    assert review_reason(invoice.model_copy(update={"line_items": []})) is not None

    row = InvoiceRow(
        **invoice.model_dump(),
        id="0" * 64,
        filename="@SUM(A1).pdf",
        read_at=datetime(2026, 3, 2, tzinfo=UTC),
    )
    cells = next(iter(list(csv.reader(io.StringIO(rows_csv([row]))))[1:]))
    assert not [cell for cell in cells if cell.startswith(("=", "+", "-", "@"))]


def test_company_site_keeps_one_signup_per_address_and_refuses_what_is_not_an_address() -> None:
    first = JoinRequest.model_validate({"email": " Ana@Example.com "})
    again = JoinRequest.model_validate({"email": "ana@example.com"})
    assert signup_id(first.email) == signup_id(again.email)
    for not_an_address in ("ana", "ana@example", "ana@example.com, sam@example.com", "<a@b.co>"):
        with pytest.raises(ValueError, match="email"):
            JoinRequest.model_validate({"email": not_an_address})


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
