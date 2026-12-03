from __future__ import annotations

import re

SSH_LOGIN_USER = "root"
"""The account every session logs in as; containers run as root."""

SSH_HOST_LIST_LIMIT = 100

_LABEL_UNSAFE = re.compile(r"[^a-z0-9-]+")


def ssh_host_label(value: str) -> str:
    label = _LABEL_UNSAFE.sub("-", value.strip().lower()).strip("-")
    if not label:
        raise ValueError(f"cannot build an SSH host name from {value!r}")
    return label


__all__ = [
    "SSH_LOGIN_USER",
    "ssh_host_label",
]
