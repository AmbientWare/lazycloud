"""Store the database URL, the API keys and the email addresses as workspace secrets."""

from getpass import getpass

from weekly_reports.app import (
    DATABASE_URL,
    OPENAI_API_KEY,
    REPORT_EMAIL_FROM,
    REPORT_EMAIL_TO,
    RESEND_API_KEY,
    SLACK_WEBHOOK_URL,
)


def main() -> None:
    database_url = getpass("Postgres connection URL: ").strip()
    if not database_url.startswith(("postgres://", "postgresql://")):
        raise SystemExit("A Postgres connection URL starts with postgresql://")
    openai_key = getpass("OpenAI API key: ").strip()
    resend_key = getpass("Resend API key: ").strip()
    webhook_url = getpass("Slack incoming webhook URL: ").strip()
    if not webhook_url.startswith("https://hooks.slack.com/"):
        raise SystemExit("A Slack incoming webhook URL starts with https://hooks.slack.com/")
    sender = input("Send the email from (an address on your Resend domain): ").strip()
    recipients = [
        address.strip()
        for address in input("Send the email to (commas between addresses): ").split(",")
        if address.strip()
    ]
    if "@" not in sender or not recipients or any("@" not in address for address in recipients):
        raise SystemExit("Give one sender address and at least one recipient address")
    DATABASE_URL.set(database_url)
    OPENAI_API_KEY.set(openai_key)
    RESEND_API_KEY.set(resend_key)
    SLACK_WEBHOOK_URL.set(webhook_url)
    REPORT_EMAIL_FROM.set(sender)
    REPORT_EMAIL_TO.set(",".join(recipients))
    print("Stored six secrets. Preview the report before it sends anything:")
    print("uv run lazycloud run weekly_reports.app:preview")


if __name__ == "__main__":
    main()
