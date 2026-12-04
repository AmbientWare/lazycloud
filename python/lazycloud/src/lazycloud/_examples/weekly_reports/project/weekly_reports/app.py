"""Send a weekly report from Postgres by email and Slack.

Store the secrets with `uv run python -m weekly_reports.configure`, then deploy
with `uv run lazycloud deploy weekly_reports.app:app`.
"""

import os
from datetime import UTC, date, datetime
from functools import partial

from lazycloud import App, Image, Map, Secret, current_task_id

from weekly_reports.delivery import send_once
from weekly_reports.models import Channel, Report, SendResult, Week
from weekly_reports.render import figures_text, report_text

app = App("weekly_reports")

DATABASE_URL = Secret("DATABASE_URL")
OPENAI_API_KEY = Secret("OPENAI_API_KEY")
RESEND_API_KEY = Secret("RESEND_API_KEY")
SLACK_WEBHOOK_URL = Secret("SLACK_WEBHOOK_URL")
REPORT_EMAIL_FROM = Secret("REPORT_EMAIL_FROM")
REPORT_EMAIL_TO = Secret("REPORT_EMAIL_TO")

RUNS = Map("weekly-reports-runs")

image = Image.from_uv(".", groups=["report"])


def build_report(week_start: str | None) -> Report:
    from weekly_reports.commentary import CommentaryError, write_commentary
    from weekly_reports.database import load_figures

    if week_start is None:
        week = Week.last_complete(datetime.now(UTC).date())
    else:
        week = Week.starting(date.fromisoformat(week_start))
    figures = load_figures(os.environ[DATABASE_URL.name], week)
    try:
        commentary = write_commentary(week.label, figures_text(figures))
    except CommentaryError as rejected:
        print(f"sending the report without commentary: {rejected}")
        commentary = None
    return Report(figures=figures, commentary=commentary)


@app.function(
    name="send-report",
    image=image,
    cron="0 9 * * 1",
    cpu=0.5,
    memory="512Mi",
    timeout_seconds=300,
    retries=2,
    retry_delay_seconds=60,
    secrets=[
        DATABASE_URL.name,
        OPENAI_API_KEY.name,
        RESEND_API_KEY.name,
        SLACK_WEBHOOK_URL.name,
        REPORT_EMAIL_FROM.name,
        REPORT_EMAIL_TO.name,
    ],
)
def send_report(week_start: str | None = None) -> SendResult:
    from weekly_reports.channels import EmailSettings, post_slack, send_email

    # Retries keep the task ID, so a retried run sends only what the first attempt did not.
    run_id = current_task_id()
    if not run_id:
        raise RuntimeError(
            "send the report remotely: uv run lazycloud run weekly_reports.app:send_report"
        )
    email = EmailSettings(
        api_key=os.environ[RESEND_API_KEY.name],
        sender=os.environ[REPORT_EMAIL_FROM.name],
        recipients=os.environ[REPORT_EMAIL_TO.name].split(","),
    )
    record = send_once(
        run_id,
        RUNS,
        build=partial(build_report, week_start),
        senders={
            Channel.EMAIL: partial(send_email, email, run_id),
            Channel.SLACK: partial(post_slack, os.environ[SLACK_WEBHOOK_URL.name]),
        },
    )
    return SendResult(week=record.report.figures.week.label, delivered=record.delivered)


@app.function(
    name="preview-report",
    image=image,
    cpu=0.5,
    memory="512Mi",
    timeout_seconds=300,
    retries=0,
    secrets=[DATABASE_URL.name, OPENAI_API_KEY.name],
)
def preview(week_start: str | None = None) -> str:
    return report_text(build_report(week_start))
