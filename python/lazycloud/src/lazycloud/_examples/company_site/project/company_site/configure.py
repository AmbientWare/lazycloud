"""Store the Resend API key and the sender address as workspace secrets."""

from getpass import getpass

from company_site.app import RESEND_API_KEY, WAITLIST_SENDER

# Resend's shared sender, which delivers only to the address that owns the Resend account.
TEST_SENDER = "Fernhill <onboarding@resend.dev>"


def main() -> None:
    api_key = getpass("Resend API key: ").strip()
    if not api_key.startswith("re_"):
        raise SystemExit("A Resend API key starts with re_")
    sender = input(f"Sender address [{TEST_SENDER}]: ").strip() or TEST_SENDER
    if "@" not in sender:
        raise SystemExit("The sender needs an email address, such as Fernhill <hello@example.com>")
    RESEND_API_KEY.set(api_key)
    WAITLIST_SENDER.set(sender)
    print(f"Stored {RESEND_API_KEY.name} and {WAITLIST_SENDER.name}.")


if __name__ == "__main__":
    main()
