from __future__ import annotations

NAME = "lazycloud"
ENV_PREFIX = NAME.upper().replace("-", "_")
HOME_DIR = f".{NAME}"

__all__ = [
    "ENV_PREFIX",
    "HOME_DIR",
    "NAME",
]
