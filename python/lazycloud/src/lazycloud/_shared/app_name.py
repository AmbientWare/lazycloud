from __future__ import annotations

import re

APP_NAME_PATTERN = re.compile(r"^[a-z][a-z0-9_]{0,62}$")


def validate_app_name(value: str) -> str:
    name = value.strip()
    if not APP_NAME_PATTERN.fullmatch(name):
        msg = (
            "app name must start with a lowercase letter, contain only lowercase letters, "
            "digits and underscores, and be at most 63 characters"
        )
        raise ValueError(msg)
    return name


__all__ = [
    "APP_NAME_PATTERN",
    "validate_app_name",
]
