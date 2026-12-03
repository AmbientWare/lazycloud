from __future__ import annotations

from pydantic import Field

from lazycloud._shared.enums import StringEnum
from lazycloud.contracts import ContractModel


class ImageBuildStepKind(StringEnum):
    Shell = "shell"
    Pip = "pip"
    UvProject = "uv_project"
    PoetryProject = "poetry_project"
    Pyproject = "pyproject"
    MicromambaEnvironment = "micromamba_environment"
    Micromamba = "micromamba"


class PythonVersion(StringEnum):
    Py310 = "3.10"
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


class LinuxArchitecture(StringEnum):
    Amd64 = "amd64"
    Arm64 = "arm64"


class ImageBuildStep(ContractModel):
    kind: ImageBuildStepKind
    args: list[str] = Field(default_factory=list)
    command: str | None = None
    groups: list[str] = Field(default_factory=list)


class ImageSpec(ContractModel):
    architecture: LinuxArchitecture = LinuxArchitecture.Amd64
    base: str = ""
    python_version: str = DEFAULT_PYTHON_VERSION
    packages: list[str] = Field(default_factory=list)
    commands: list[str] = Field(default_factory=list)
    build_steps: list[ImageBuildStep] = Field(default_factory=list)
    env: dict[str, str] = Field(default_factory=dict)
    workdir: str = "/workspace"
    dockerfile: str | None = None
    context_path: str | None = None
    context_digest: str | None = None
    include_files_patterns: list[str] = Field(default_factory=list)
    credential_keys: list[str] = Field(default_factory=list)
    secrets: list[str] = Field(default_factory=list)
    gpu: str | None = None
    image_id: str | None = None
    ignore_python: bool = False


__all__ = [
    "DEFAULT_PYTHON_VERSION",
    "PROJECT_BUILD_STEP_KINDS",
    "ImageBuildStep",
    "ImageBuildStepKind",
    "ImageSpec",
    "LinuxArchitecture",
    "PythonVersion",
]
