from __future__ import annotations

import re

from lazycloud._shared.resources import parse_mebibytes

DISK_ROOT_MOUNT_PATH = "/"
"""A devbox's own disk is mounted here and holds the container's writable root layer.

Everything the container writes outside its volumes and other disks then
survives a restart: packages it installs, dotfiles, and its working trees.
"""

DISK_NAME_PATTERN = re.compile(r"^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$")
MIN_DISK_SIZE_BYTES = 1024**3
MAX_DISK_SIZE_BYTES = 1024**4
MIN_DEVBOX_DISK_SIZE_BYTES = 10 * 1024**3


def validate_disk_name(value: str) -> str:
    name = value.strip()
    if not DISK_NAME_PATTERN.fullmatch(name):
        msg = (
            "disk name must be 1-63 lowercase letters, digits, or hyphens, "
            "starting and ending with a letter or digit"
        )
        raise ValueError(msg)
    return name


def parse_disk_size_bytes(value: str) -> int:
    size = parse_mebibytes(value) * 1024**2
    if size < MIN_DISK_SIZE_BYTES:
        msg = "disk size must be at least 1Gi"
        raise ValueError(msg)
    if size > MAX_DISK_SIZE_BYTES:
        msg = "disk size must be at most 1Ti"
        raise ValueError(msg)
    return size


def parse_devbox_disk_size_bytes(value: str) -> int:
    size = parse_disk_size_bytes(value)
    if size < MIN_DEVBOX_DISK_SIZE_BYTES:
        msg = f"a devbox's disk must be at least 10Gi, not {value!r}"
        raise ValueError(msg)
    return size


def validate_disk_mount_path(value: str) -> str:
    if not value.startswith("/"):
        msg = "disk mount_path must be absolute"
        raise ValueError(msg)
    if value == DISK_ROOT_MOUNT_PATH:
        msg = "a devbox makes its own root disk; give this one another mount_path"
        raise ValueError(msg)
    if value.rstrip("/") != value:
        msg = "disk mount_path must not end with a slash"
        raise ValueError(msg)
    if any(part in {".", ".."} for part in value.split("/")):
        msg = "disk mount_path must not contain . or .. segments"
        raise ValueError(msg)
    return value


__all__ = [
    "DISK_NAME_PATTERN",
    "DISK_ROOT_MOUNT_PATH",
    "MAX_DISK_SIZE_BYTES",
    "MIN_DEVBOX_DISK_SIZE_BYTES",
    "MIN_DISK_SIZE_BYTES",
    "parse_devbox_disk_size_bytes",
    "parse_disk_size_bytes",
    "validate_disk_mount_path",
    "validate_disk_name",
]
