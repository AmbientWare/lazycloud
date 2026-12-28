from __future__ import annotations

import re


def binary_size(size_bytes: int) -> str:
    size, unit = float(size_bytes), "B"
    for larger in ("KiB", "MiB", "GiB", "TiB"):
        if size < 1024:
            break
        size, unit = size / 1024, larger
    return f"{size:.1f}".removesuffix(".0") + f" {unit}"


_SIZE = re.compile(r"(\d+(?:\.\d+)?)(?:ki?|m[ib]?|g[ib]?|t[ib]?)?", re.IGNORECASE)
_UNITS: dict[str, float] = {"k": 1 / 1024, "m": 1, "g": 1024, "t": 1024**2}


def parse_mebibytes(size: str) -> int:
    text = size.strip()
    parts = _SIZE.fullmatch(text)
    if parts is None:
        raise ValueError(f"{size!r} is not a size such as 512Mi or 4Gi")
    unit = text[parts.end(1) :][:1].lower()
    return int(float(parts[1]) * _UNITS.get(unit, 1))
