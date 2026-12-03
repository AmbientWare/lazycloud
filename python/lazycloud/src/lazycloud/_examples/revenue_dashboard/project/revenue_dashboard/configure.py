"""Store the Stripe API key and the dashboard key as workspace secrets."""

from getpass import getpass

from revenue_dashboard.app import DASHBOARD_KEY, STRIPE_API_KEY
from revenue_dashboard.auth import MIN_KEY_LENGTH, WeakKeyError, check_key_strength

STRIPE_KEY_PREFIXES = ("sk_", "rk_")


def main() -> None:
    stripe_key = getpass("Stripe API key (a test-mode or restricted key works): ").strip()
    if not stripe_key.startswith(STRIPE_KEY_PREFIXES):
        raise SystemExit("A Stripe API key starts with sk_ or rk_")
    dashboard_key = getpass(f"Choose a dashboard key of {MIN_KEY_LENGTH} or more characters: ")
    try:
        check_key_strength(dashboard_key)
    except WeakKeyError as error:
        raise SystemExit(str(error)) from error
    STRIPE_API_KEY.set(stripe_key)
    DASHBOARD_KEY.set(dashboard_key)
    print(f"Stored {STRIPE_API_KEY.name} and {DASHBOARD_KEY.name}.")


if __name__ == "__main__":
    main()
