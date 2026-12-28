from __future__ import annotations

import os
import shlex
import subprocess
import sys
import tomllib
import urllib.error
import urllib.request
from collections.abc import Iterator, Mapping, Sequence
from dataclasses import dataclass
from enum import StrEnum
from importlib import metadata
from pathlib import Path

from packaging.requirements import InvalidRequirement, Requirement
from packaging.utils import canonicalize_name
from pydantic import BaseModel, Field, ValidationError

DISTRIBUTION = "lazycloud-client"
PYPI_RELEASE_URL = f"https://pypi.org/pypi/{DISTRIBUTION}/json"
_PYPI_TIMEOUT_SECONDS = 10


class InstallerKind(StrEnum):
    uv_project = "uv project"
    uv_tool = "uv tool"
    pipx = "pipx"
    uv_pip = "uv pip"
    pip = "pip"


@dataclass(frozen=True, slots=True)
class Installation:
    kind: InstallerKind
    command: tuple[str, ...]
    environment: Path
    executable: Path
    project: Path | None = None

    def read_version(self) -> str:
        result = subprocess.run(
            (
                str(self.executable),
                "-I",
                "-c",
                f"from importlib.metadata import version; print(version({DISTRIBUTION!r}))",
            ),
            check=False,
            capture_output=True,
            text=True,
        )
        if result.returncode != 0:
            raise SelfUpdateError(f"could not verify {DISTRIBUTION} in {self.environment}")
        return result.stdout.strip()


class SelfUpdateError(RuntimeError):
    pass


class _PypiInfo(BaseModel):
    version: str


class _PypiDocument(BaseModel):
    info: _PypiInfo


class _Project(BaseModel):
    dependencies: list[str] = []
    extras: dict[str, list[str]] = Field(default={}, alias="optional-dependencies")


class _Pyproject(BaseModel):
    project: _Project = _Project()
    groups: dict[str, list[object]] = Field(default={}, alias="dependency-groups")

    def requirements(self) -> Iterator[tuple[tuple[str, ...], Sequence[object]]]:
        yield (), self.project.dependencies
        for extra, requirements in self.project.extras.items():
            yield ("--optional", extra), requirements
        for group, requirements in self.groups.items():
            yield ("--group", group), requirements


def detect_installation(
    *,
    prefix: Path,
    executable: Path,
    installer: str,
    environ: Mapping[str, str],
    home: Path,
    cwd: Path,
) -> Installation:
    resolved_prefix = prefix.resolve()
    if _within(resolved_prefix, _uv_tool_dir(environ, home)):
        return Installation(
            InstallerKind.uv_tool,
            ("uv", "tool", "upgrade", DISTRIBUTION),
            resolved_prefix,
            executable,
        )
    if any(_within(resolved_prefix, root) for root in _pipx_venv_dirs(environ, home)):
        return Installation(
            InstallerKind.pipx,
            ("pipx", "upgrade", DISTRIBUTION),
            resolved_prefix,
            executable,
        )
    project = _uv_project(resolved_prefix, cwd, environ)
    if project is not None:
        return Installation(
            InstallerKind.uv_project,
            (
                "uv",
                "sync",
                "--project",
                str(project),
                "--inexact",
                "--upgrade-package",
                DISTRIBUTION,
            ),
            resolved_prefix,
            executable,
            project,
        )
    if installer.strip().lower() == "uv":
        return Installation(
            InstallerKind.uv_pip,
            ("uv", "pip", "install", "--upgrade", "--python", str(executable), DISTRIBUTION),
            resolved_prefix,
            executable,
        )
    return Installation(
        InstallerKind.pip,
        (str(executable), "-m", "pip", "install", "--upgrade", DISTRIBUTION),
        resolved_prefix,
        executable,
    )


def current_installation() -> Installation:
    try:
        distribution = metadata.distribution(DISTRIBUTION)
    except metadata.PackageNotFoundError as exc:
        msg = f"{DISTRIBUTION} is not installed as a package; update the checkout instead"
        raise SelfUpdateError(msg) from exc
    return detect_installation(
        prefix=Path(sys.prefix),
        executable=Path(sys.executable),
        installer=distribution.read_text("INSTALLER") or "",
        environ=os.environ,
        home=Path.home(),
        cwd=Path.cwd(),
    )


def upgrade_command(version: str) -> str:
    if runs_as_a_tool():
        return "lazycloud update"
    installation = current_installation()
    if installation.project is None:
        return shlex.join(installation.command)
    return pin_command(installation.project, version) or f"uv sync --upgrade-package {DISTRIBUTION}"


def pin_command(project: Path, version: str) -> str | None:
    try:
        declared = _Pyproject.model_validate(
            tomllib.loads((project / "pyproject.toml").read_text())
        )
    except (OSError, ValueError):
        return None
    for options, requirements in declared.requirements():
        for text in requirements:
            requirement = _requirement(text)
            if requirement is None or canonicalize_name(requirement.name) != DISTRIBUTION:
                continue
            if requirement.specifier.contains(version, prereleases=True):
                continue
            extras = f"[{','.join(sorted(requirement.extras))}]" if requirement.extras else ""
            return shlex.join(("uv", "add", *options, f"{DISTRIBUTION}{extras}=={version}"))
    return None


def _requirement(text: object) -> Requirement | None:
    try:
        return Requirement(text) if isinstance(text, str) else None
    except InvalidRequirement:
        return None


def runs_as_a_tool() -> bool:
    """Whether this is the global CLI, in an environment of its own."""
    prefix, home = Path(sys.prefix).resolve(), Path.home()
    roots = (_uv_tool_dir(os.environ, home), *_pipx_venv_dirs(os.environ, home))
    return any(_within(prefix, root) for root in roots)


def _uv_project(prefix: Path, cwd: Path, environ: Mapping[str, str]) -> Path | None:
    start = Path(environ.get("UV_PROJECT", cwd)).resolve()
    for candidate in dict.fromkeys((prefix.parent, start, *start.parents)):
        if not (candidate / "uv.lock").is_file() or not (candidate / "pyproject.toml").is_file():
            continue
        environment = Path(environ.get("UV_PROJECT_ENVIRONMENT", ".venv"))
        if not environment.is_absolute():
            environment = candidate / environment
        if environment.resolve() == prefix:
            return candidate
    return None


def installed_version() -> str:
    try:
        return metadata.version(DISTRIBUTION)
    except metadata.PackageNotFoundError as exc:
        msg = f"{DISTRIBUTION} is not installed as a package; update the checkout instead"
        raise SelfUpdateError(msg) from exc


def latest_version() -> str:
    request = urllib.request.Request(PYPI_RELEASE_URL, headers={"Accept": "application/json"})
    try:
        with urllib.request.urlopen(request, timeout=_PYPI_TIMEOUT_SECONDS) as response:
            raw = response.read()
    except (urllib.error.URLError, TimeoutError) as exc:
        msg = f"could not read the latest {DISTRIBUTION} release from PyPI: {exc}"
        raise SelfUpdateError(msg) from exc
    try:
        document = _PypiDocument.model_validate_json(raw)
    except ValidationError as exc:
        msg = f"PyPI returned no version for {DISTRIBUTION}"
        raise SelfUpdateError(msg) from exc
    return document.info.version


def _within(path: Path, root: Path | None) -> bool:
    if root is None:
        return False
    try:
        path.relative_to(root.resolve())
    except ValueError:
        return False
    return True


def _uv_tool_dir(environ: Mapping[str, str], home: Path) -> Path:
    configured = environ.get("UV_TOOL_DIR")
    if configured:
        return Path(configured)
    data_home = environ.get("XDG_DATA_HOME")
    base = Path(data_home) if data_home else home / ".local" / "share"
    return base / "uv" / "tools"


def _pipx_venv_dirs(environ: Mapping[str, str], home: Path) -> tuple[Path, ...]:
    configured = environ.get("PIPX_HOME")
    if configured:
        return (Path(configured) / "venvs",)
    data_home = environ.get("XDG_DATA_HOME")
    base = Path(data_home) if data_home else home / ".local" / "share"
    return (base / "pipx" / "venvs", home / ".local" / "pipx" / "venvs")
