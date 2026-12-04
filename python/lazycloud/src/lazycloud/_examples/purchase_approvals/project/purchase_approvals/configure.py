"""Store the Slack webhook URL as a workspace secret."""

from getpass import getpass

from purchase_approvals.app import SLACK_WEBHOOK_URL


def main() -> None:
    webhook_url = getpass("Slack incoming webhook URL: ").strip()
    if not webhook_url.startswith("https://hooks.slack.com/"):
        raise SystemExit("A Slack incoming webhook URL starts with https://hooks.slack.com/")
    SLACK_WEBHOOK_URL.set(webhook_url)
    print(f"Stored {SLACK_WEBHOOK_URL.name}.")


if __name__ == "__main__":
    main()
