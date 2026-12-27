from __future__ import annotations

from enum import StrEnum

from pydantic import Field

from lazycloud.contracts import ContractModel


class ImageBuildStepKind(StrEnum):
    Shell = "shell"
    Docker = "docker"
    Pip = "pip"
    UvProject = "uv_project"
    PoetryProject = "poetry_project"
    Pyproject = "pyproject"
    MicromambaEnvironment = "micromamba_environment"
    Micromamba = "micromamba"


class PythonVersion(StrEnum):
    Py311 = "3.11"
    Py312 = "3.12"
    Py313 = "3.13"
    Py314 = "3.14"


DEFAULT_PYTHON_VERSION = PythonVersion.Py312.value


PROJECT_BUILD_STEP_KINDS = frozenset(
    {
        ImageBuildStepKind.UvProject,
        ImageBuildStepKind.PoetryProject,
        ImageBuildStepKind.Pyproject,
        ImageBuildStepKind.MicromambaEnvironment,
    }
)


class LinuxArchitecture(StrEnum):
    Amd64 = "amd64"
    Arm64 = "arm64"


class ImageBuildStep(ContractModel):
    kind: ImageBuildStepKind
    args: list[str] = Field(default_factory=list)
    command: str | None = None
    groups: list[str] = Field(default_factory=list)


__all__ = [
    "DEFAULT_PYTHON_VERSION",
    "PROJECT_BUILD_STEP_KINDS",
    "ImageBuildStep",
    "ImageBuildStepKind",
    "LinuxArchitecture",
    "PythonVersion",
]
