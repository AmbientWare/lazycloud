from __future__ import annotations

import re

APP_SLUG_PATTERN = re.compile(r"^[a-z][a-z0-9_]{0,62}$")


def validate_app_slug(value: str) -> str:
    slug = value.strip()
    if not APP_SLUG_PATTERN.fullmatch(slug):
        msg = (
            "app slug must start with a lowercase letter, contain only lowercase letters, "
            "digits and underscores, and be at most 63 characters"
        )
        raise ValueError(msg)
    return slug


__all__ = [
    "APP_SLUG_PATTERN",
    "validate_app_slug",
]
