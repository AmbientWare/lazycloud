"""Store the OpenAI API key as a workspace secret."""

from getpass import getpass

from invoice_reader.app import OPENAI_API_KEY


def main() -> None:
    openai_key = getpass("OpenAI API key: ").strip()
    if not openai_key:
        raise SystemExit(f"{OPENAI_API_KEY.name} needs a value")
    OPENAI_API_KEY.set(openai_key)
    print(f"Stored {OPENAI_API_KEY.name}.")


if __name__ == "__main__":
    main()
