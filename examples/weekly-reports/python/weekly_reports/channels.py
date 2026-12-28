"""Send a report by email through Resend and to a Slack incoming webhook."""

import httpx
from pydantic import BaseModel

from weekly_reports.delivery import DeliveryError
from weekly_reports.models import Report
from weekly_reports.render import figures_text, report_html, report_text, title

RESEND_URL = "https://api.resend.com/emails"


class EmailSettings(BaseModel):
    api_key: str
    sender: str
    recipients: list[str]


def send_email(settings: EmailSettings, run_id: str, report: Report) -> None:
    try:
        response = httpx.post(
            RESEND_URL,
            headers={
                "Authorization": f"Bearer {settings.api_key}",
                # Resend sends one email per key for 24 hours, so a retry that
                # follows a lost answer does not send a second copy.
                "Idempotency-Key": f"weekly-report-{run_id}",
            },
            json={
                "from": settings.sender,
                "to": settings.recipients,
                "subject": title(report.figures),
                "html": report_html(report),
                "text": report_text(report),
            },
            timeout=20,
        )
    except httpx.HTTPError as exc:
        raise DeliveryError(f"could not reach Resend: {type(exc).__name__}") from exc
    if not response.is_success:
        raise DeliveryError(f"Resend answered {response.status_code}: {response.text[:200]}")


def slack_message(report: Report) -> dict[str, str]:
    figures = report.figures
    commentary = f"{_escape(report.commentary)}\n" if report.commentary else ""
    return {
        "text": (
            f"*{_escape(title(figures))}*\n{commentary}```\n{_escape(figures_text(figures))}\n```"
        )
    }


def post_slack(webhook_url: str, report: Report) -> None:
    try:
        response = httpx.post(webhook_url, json=slack_message(report), timeout=10)
    except httpx.HTTPError as exc:
        # The webhook URL is the credential, and httpx errors quote it.
        raise DeliveryError(f"could not reach Slack: {type(exc).__name__}") from None
    if not response.is_success:
        raise DeliveryError(f"Slack answered {response.status_code}")


def _escape(text: str) -> str:
    # Product names and commentary must not become a mention or a link.
    return text.replace("&", "&amp;").replace("<", "&lt;").replace(">", "&gt;")
