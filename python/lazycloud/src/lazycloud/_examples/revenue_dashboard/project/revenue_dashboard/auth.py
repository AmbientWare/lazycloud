"""The dashboard key: checked once at sign-in, then carried as a signed session cookie."""

import hashlib
import hmac

MIN_KEY_LENGTH = 16
SESSION_SECONDS = 12 * 60 * 60


class WeakKeyError(ValueError):
    pass


def check_key_strength(key: str) -> str:
    if len(key) < MIN_KEY_LENGTH:
        raise WeakKeyError(f"the dashboard key needs at least {MIN_KEY_LENGTH} characters")
    return key


def key_matches(candidate: str, key: str) -> bool:
    return hmac.compare_digest(candidate.encode(), key.encode())


def bearer_matches(authorization: str | None, key: str) -> bool:
    scheme, _, token = (authorization or "").partition(" ")
    return scheme.lower() == "bearer" and key_matches(token, key)


def _signature(key: str, expires: int) -> str:
    return hmac.new(key.encode(), f"session\n{expires}".encode(), hashlib.sha256).hexdigest()


def new_session(key: str, *, now: float) -> str:
    """A cookie value that proves a sign-in until it expires or the key changes."""
    expires = int(now) + SESSION_SECONDS
    return f"{expires}.{_signature(key, expires)}"


def session_valid(key: str, session: str | None, *, now: float) -> bool:
    expires_text, _, signature = (session or "").partition(".")
    if not expires_text.isascii() or not expires_text.isdigit() or len(expires_text) > 12:
        return False
    expires = int(expires_text)
    expected = _signature(key, expires).encode()
    return now < expires and hmac.compare_digest(signature.encode(), expected)
