"""Store the Stripe API key as a workspace secret."""

from getpass import getpass

from revenue_dashboard.app import STRIPE_API_KEY

STRIPE_KEY_PREFIXES = ("sk_", "rk_")


def main() -> None:
    stripe_key = getpass("Stripe API key (a test-mode or restricted key works): ").strip()
    if not stripe_key.startswith(STRIPE_KEY_PREFIXES):
        raise SystemExit("A Stripe API key starts with sk_ or rk_")
    STRIPE_API_KEY.set(stripe_key)
    print(f"Stored {STRIPE_API_KEY.name}.")


if __name__ == "__main__":
    main()
