"""Who is asking: a name and one of two shared keys, sent as an HTTP Basic sign-in."""

import base64
import hmac
from dataclasses import dataclass
from enum import StrEnum

MIN_KEY_LENGTH = 16
MAX_NAME_LENGTH = 60


class Role(StrEnum):
    REQUESTER = "requester"
    APPROVER = "approver"


@dataclass(frozen=True)
class Person:
    name: str
    role: Role


@dataclass(frozen=True)
class AccessKeys:
    team: str
    approver: str


class WeakKeysError(ValueError):
    pass


def check_keys(keys: AccessKeys) -> AccessKeys:
    if min(len(keys.team), len(keys.approver)) < MIN_KEY_LENGTH:
        raise WeakKeysError(f"each key needs at least {MIN_KEY_LENGTH} characters")
    if keys.team == keys.approver:
        raise WeakKeysError("the approver key must differ from the team key")
    return keys


def identify(authorization: str | None, keys: AccessKeys) -> Person | None:
    """The person a Basic `Authorization` header names, or None when its password is neither key.

    The username is the name the person typed and is not checked against anything.
    The password decides the role.
    """
    scheme, _, encoded = (authorization or "").partition(" ")
    if scheme.lower() != "basic":
        return None
    try:
        decoded = base64.b64decode(encoded, validate=True).decode()
    except ValueError:
        return None
    name, _, password = decoded.partition(":")
    name = name.strip()
    if not name or len(name) > MAX_NAME_LENGTH:
        return None
    if _same(password, keys.approver):
        return Person(name, Role.APPROVER)
    if _same(password, keys.team):
        return Person(name, Role.REQUESTER)
    return None


def _same(given: str, expected: str) -> bool:
    return hmac.compare_digest(given.encode(), expected.encode())
