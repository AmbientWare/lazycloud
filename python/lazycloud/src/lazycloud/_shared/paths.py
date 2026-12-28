from __future__ import annotations

import os
import posixpath
from pathlib import Path

from lazycloud._shared.app_identity import ENV_PREFIX, HOME_DIR

HOME_ENV = f"{ENV_PREFIX}_HOME"


def state_home() -> Path:
    raw = os.environ.get(HOME_ENV, f"~/{HOME_DIR}")
    return Path(raw).expanduser().resolve()


def path_within(path: str) -> str | None:
    normal = posixpath.normpath(path)
    return None if normal.startswith(("/", "../")) or normal == ".." else normal


__all__ = ["HOME_ENV", "path_within", "state_home"]
