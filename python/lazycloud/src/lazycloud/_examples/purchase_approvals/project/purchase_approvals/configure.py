"""Store the team key, the approver key and the Slack webhook URL as workspace secrets."""

from getpass import getpass

from purchase_approvals.access import MIN_KEY_LENGTH, AccessKeys, WeakKeysError, check_keys
from purchase_approvals.app import APPROVER_KEY, SLACK_WEBHOOK_URL, TEAM_KEY


def main() -> None:
    team = getpass(f"Choose a team key of {MIN_KEY_LENGTH} or more characters: ")
    approver = getpass(f"Choose an approver key of {MIN_KEY_LENGTH} or more characters: ")
    try:
        keys = check_keys(AccessKeys(team=team, approver=approver))
    except WeakKeysError as error:
        raise SystemExit(str(error)) from error
    webhook_url = getpass("Slack incoming webhook URL: ").strip()
    if not webhook_url.startswith("https://hooks.slack.com/"):
        raise SystemExit("A Slack incoming webhook URL starts with https://hooks.slack.com/")
    TEAM_KEY.set(keys.team)
    APPROVER_KEY.set(keys.approver)
    SLACK_WEBHOOK_URL.set(webhook_url)
    print(f"Stored {TEAM_KEY.name}, {APPROVER_KEY.name} and {SLACK_WEBHOOK_URL.name}.")


if __name__ == "__main__":
    main()
