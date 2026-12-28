from __future__ import annotations

from enum import StrEnum

from pydantic import Field

from lazycloud.contracts import ContractModel


class ImageBuildStepKind(StrEnum):
    shell = "shell"
    docker = "docker"
    pip = "pip"
    uv_project = "uv_project"
    poetry_project = "poetry_project"
    pyproject = "pyproject"
    micromamba_environment = "micromamba_environment"
    micromamba = "micromamba"


PYTHON_VERSIONS = ("3.11", "3.12", "3.13", "3.14")
DEFAULT_PYTHON_VERSION = "3.12"


PROJECT_BUILD_STEP_KINDS = frozenset(
    {
        ImageBuildStepKind.uv_project,
        ImageBuildStepKind.poetry_project,
        ImageBuildStepKind.pyproject,
        ImageBuildStepKind.micromamba_environment,
    }
)


class Architecture(StrEnum):
    amd64 = "amd64"
    arm64 = "arm64"


class ImageBuildStep(ContractModel):
    kind: ImageBuildStepKind
    args: list[str] = Field(default_factory=list)
    command: str | None = None
    groups: list[str] = Field(default_factory=list)


__all__ = [
    "DEFAULT_PYTHON_VERSION",
    "PROJECT_BUILD_STEP_KINDS",
    "PYTHON_VERSIONS",
    "Architecture",
    "ImageBuildStep",
    "ImageBuildStepKind",
]
