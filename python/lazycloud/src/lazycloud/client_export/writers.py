"""What a language's writer of typed packages gives the exporter."""

from __future__ import annotations

from collections.abc import Callable, Sequence
from dataclasses import dataclass, field
from pathlib import Path

from lazycloud.client_export.contracts import ExportedApp


@dataclass(frozen=True, slots=True)
class WrittenPackage:
    # What a program imports.
    name: str
    path: Path
    # Workloads the language has no typed call for, and why.
    skipped: dict[str, str] = field(default_factory=dict[str, str])


@dataclass(frozen=True, slots=True)
class ClientWriter:
    """`write` puts one app's package under the output directory, which holds those of `apps`."""

    default_output: Path
    write: Callable[[Path, ExportedApp, Sequence[str]], WrittenPackage]


__all__ = ["ClientWriter", "WrittenPackage"]
