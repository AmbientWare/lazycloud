from __future__ import annotations

import copy
import fnmatch
import hashlib
import io
import json
import os
import zipfile
from collections.abc import Iterator, Mapping, Sequence
from dataclasses import dataclass
from pathlib import Path
from typing import TYPE_CHECKING, Any, Self, TypedDict, Unpack

from pydantic import JsonValue, TypeAdapter, ValidationError

from lazycloud._shared.errors import rejected_values
from lazycloud._shared.image_building import load_requirements_file, sanitize_python_packages
from lazycloud._shared.image_building.authoring import (
    DEFAULT_PYTHON_VERSION,
    PROJECT_BUILD_STEP_KINDS,
    Architecture,
    ImageBuildStep,
    ImageBuildStepKind,
)
from lazycloud._shared.image_building.credentials import (
    GOOGLE_CREDENTIALS,
    ImageCredentials,
    credential_names,
    dedupe_names,
)
from lazycloud._shared.image_building.python import normalize_python_version, python_minor_version
from lazycloud._shared.paths import path_within
from lazycloud.agents import Agent, agent_install_commands
from lazycloud.exceptions import ConfigurationError

if TYPE_CHECKING:
    from lazycloud.abstractions.image_project import ImageProject
    from lazycloud.clients.api import ApiClient
    from lazycloud.contracts import app
    from lazycloud.contracts.api import ImageDefinition
    from lazycloud.results import ImageInfo


@dataclass(frozen=True)
class BuiltImage:
    """An image that is ready, as a workload's spec names it."""

    architecture: Architecture
    image_id: str
    python_version: str | None = None

    def spec_fields(self) -> dict[str, str]:
        fields = {"image_id": self.image_id}
        if self.python_version is not None:
            fields["python_version"] = python_minor_version(self.python_version)
        return fields


@dataclass(frozen=True)
class ImageVerification:
    """Whether the platform accepts an image and has it ready, and why not."""

    image_id: str
    valid: bool
    ready: bool
    reason: str = ""
    build_id: str = ""


@dataclass(frozen=True)
class ImageBuildContext:
    digest: str
    data: bytes


class ProjectImageOptions(TypedDict, total=False):
    """The options of `Image` that go with a project's own dependencies.

    The project's folder is the build context, and `include` adds to the files of
    it that the install reads.
    """

    base: str | None
    credentials: ImageCredentials
    include: Sequence[str]
    python_version: str | None
    python_packages: Sequence[str] | str | Path
    commands: Sequence[str]
    env: Mapping[str, str]
    secrets: Sequence[str]
    docker: bool
    gpu: str | None
    architecture: Architecture | str | None
    workspace: str | None


class Image:
    """What a workload's containers start from.

    Give `id` for an image that is already built, and nothing else with it.
    The rest is built in this order: `base` or `dockerfile`, Python and
    `python_packages`, Docker, then `commands`.

    Args:
        id: An image the workspace built or published.
        base: A registry image to start from.
        credentials: What the registry of `base` asks for: the names of
            environment variables to read, or a mapping with their values.
        dockerfile: The path of a Dockerfile to build. It names its own base.
        context_dir: The build context, by default the Dockerfile's folder.
        include: The paths or patterns of the context the build reads, by default all.
        python_version: The Python to install, such as "3.13".
        python_packages: Requirements, or the path of a requirements file.
        commands: Shell commands to run, in order.
        env: Environment variables of the build and of every container.
        secrets: Workspace secrets the build reads.
        docker: Install Docker.
        gpu: The GPU model to build on.
        architecture: "amd64" or "arm64". Without it, that of the machine the
            workload names, or else amd64.
        workspace: The workspace `build`, `verify` and `delete` act in.
    """

    def __init__(
        self,
        id: str | None = None,
        *,
        base: str | None = None,
        credentials: ImageCredentials = None,
        dockerfile: str | Path | None = None,
        context_dir: str | Path | None = None,
        include: Sequence[str] = (),
        python_version: str | None = None,
        python_packages: Sequence[str] | str | Path = (),
        commands: Sequence[str] = (),
        env: Mapping[str, str] | None = None,
        secrets: Sequence[str] = (),
        docker: bool = False,
        gpu: str | None = None,
        architecture: Architecture | str | None = None,
        workspace: str | None = None,
    ) -> None:
        if id is not None:
            if not id.strip():
                raise ValueError("an image ID cannot be blank")
            built_from = (base, credentials, dockerfile, context_dir, include, python_version)
            added = (python_packages, commands, env, secrets, docker, gpu, architecture)
            if any(built_from) or any(added):
                raise ValueError("an image with an ID is already built; set nothing else with it")
        if dockerfile is not None and base:
            raise ValueError("a Dockerfile names its own base image; set dockerfile or base")
        self._id = id
        self._workspace = workspace
        self._architecture = Architecture(architecture or Architecture.Amd64)
        # Without a chosen architecture an image is built for the joined machine
        # its workload names, and for amd64 where it names none.
        self._follows_machine = architecture is None and id is None
        self._base = base or None
        self._credentials = credentials
        # None for an image that installs no Python.
        self._python_version: str | None = normalize_python_version(
            python_version or DEFAULT_PYTHON_VERSION
        )
        self._python_packages = _python_packages(python_packages)
        self._project_steps: tuple[ImageBuildStep, ...] = ()
        self._steps = (
            *([ImageBuildStep(kind=ImageBuildStepKind.Docker)] if docker else []),
            *_shell_steps(commands),
        )
        self._env = dict(env or {})
        self._secrets = tuple(secrets)
        self._gpu = gpu
        self._agents: tuple[Agent, ...] = ()
        self._dockerfile: str | None = None
        self._context: Path | None = None
        self._include = tuple(_context_pattern(pattern) for pattern in include)
        if dockerfile is not None:
            self._dockerfile = Path(dockerfile).read_text(encoding="utf-8")
            self._context = Path(dockerfile).parent
        elif include:
            self._context = Path()
        if context_dir is not None:
            self._context = Path(context_dir)

    @classmethod
    def from_uv(
        cls,
        path: str | Path = ".",
        *,
        extras: Sequence[str] = (),
        groups: Sequence[str] = (),
        **options: Unpack[ProjectImageOptions],
    ) -> Self:
        """The locked dependencies of a uv project, with the other options of `Image`."""
        return cls._from_python_project(ImageBuildStepKind.UvProject, path, extras, groups, options)

    @classmethod
    def from_poetry(
        cls,
        path: str | Path = ".",
        *,
        extras: Sequence[str] = (),
        groups: Sequence[str] = (),
        **options: Unpack[ProjectImageOptions],
    ) -> Self:
        """The locked dependencies of a Poetry project, with the other options of `Image`."""
        return cls._from_python_project(
            ImageBuildStepKind.PoetryProject, path, extras, groups, options
        )

    @classmethod
    def from_pyproject(
        cls,
        path: str | Path = ".",
        *,
        extras: Sequence[str] = (),
        groups: Sequence[str] = (),
        **options: Unpack[ProjectImageOptions],
    ) -> Self:
        """The dependencies a pyproject.toml lists, with the other options of `Image`."""
        return cls._from_python_project(ImageBuildStepKind.Pyproject, path, extras, groups, options)

    @classmethod
    def from_micromamba(
        cls, path: str | Path = "environment.yml", **options: Unpack[ProjectImageOptions]
    ) -> Self:
        """The dependencies of a conda environment file, with the other options of `Image`."""
        from lazycloud.abstractions.image_project import load_conda_environment

        project = load_conda_environment(path, python_version=options.get("python_version"))
        return cls._from_project(project, options)

    @classmethod
    def _from_python_project(
        cls,
        kind: ImageBuildStepKind,
        path: str | Path,
        extras: Sequence[str],
        groups: Sequence[str],
        options: ProjectImageOptions,
    ) -> Self:
        from lazycloud.abstractions.image_project import load_python_project

        project = load_python_project(
            path,
            kind=kind,
            python_version=options.get("python_version"),
            extras=extras,
            groups=groups,
        )
        return cls._from_project(project, options)

    @classmethod
    def _from_project(cls, project: ImageProject, options: ProjectImageOptions) -> Self:
        if refused := options.keys() - ProjectImageOptions.__annotations__.keys():
            raise TypeError(f"an image of a project does not take {', '.join(sorted(refused))}")
        options["python_version"] = project.python_version
        image = cls(**options)
        image._context = project.root
        image._include = (*project.context_entries, *image._include)
        # A project's install may replace what is already there, so the packages
        # added to it come after.
        image._project_steps = (
            project.step,
            *_package_steps(ImageBuildStepKind.Pip, image._python_packages),
        )
        image._python_packages = ()
        return image

    @classmethod
    def _from_manifest(cls, declared: app.Image) -> Self:
        """The image a program described in its manifest, built as one defined here is."""
        from lazycloud.contracts.api import ImageDefinition

        if declared.image_id is not None:
            return cls(declared.image_id)
        definition = ImageDefinition.model_validate(declared.definition or {})
        release = definition.python_version
        image = cls(
            base=definition.base_image,
            credentials=definition.base_image_credentials,
            architecture=definition.architecture.value,
            env=definition.env,
            secrets=[secret.root for secret in definition.secrets or ()],
            gpu=definition.gpu,
        )
        image._python_version = (
            f"micromamba{release}" if release is not None and definition.micromamba else release
        )
        image._python_packages = tuple(package.root for package in definition.python_packages or ())
        image._follows_machine = declared.follows_machine
        image._steps = (
            *(
                ImageBuildStep.model_validate(step.model_dump(exclude_none=True))
                for step in definition.steps or ()
            ),
            *_shell_steps([command.root for command in definition.commands or ()]),
        )
        image._dockerfile = definition.dockerfile
        image._agents = tuple(Agent(agent) for agent in declared.agent_harnesses or ())
        if declared.context is not None:
            image._context = Path(declared.context.directory)
            image._include = tuple(declared.context.include or ())
        return image

    def add_micromamba_packages(
        self, packages: Sequence[str] | str | Path, *, channels: Sequence[str] = ()
    ) -> Self:
        """Install conda packages into an image made by `from_micromamba`."""
        if not (self._python_version or "").startswith("micromamba"):
            raise ValueError("micromamba must be enabled before adding micromamba packages")
        self._project_steps = (
            *self._project_steps,
            *_package_steps(
                ImageBuildStepKind.Micromamba,
                [*_python_packages(packages), *(f"-c {channel}" for channel in channels)],
            ),
        )
        return self

    def build(self) -> ImageInfo:
        """Make the image ready, building it unless it already is.

        Raises ImageBuildError when the platform refuses it or its build fails.
        """
        from lazycloud.abstractions.image_build import ImageBuildOperation
        from lazycloud.control import api_session

        client, workspace = api_session(self._workspace)
        with ImageBuildOperation(self, client, workspace) as operation:
            operation.verify()
            return operation.finish()

    def verify(self) -> ImageVerification:
        """Ask whether the image is ready, without building it.

        One the platform refuses has `valid=False`, and `reason` says why.
        """
        from lazycloud.abstractions.image_build import resolve_image
        from lazycloud.control import api_session

        return resolve_image(self, *api_session(self._workspace)).verification

    def delete(self) -> None:
        """Delete this image from the workspace; refused while something there uses it."""
        from lazycloud.abstractions.image_build import resolve_image
        from lazycloud.control import api_session
        from lazycloud.exceptions import ImageBuildError

        client, workspace = api_session(self._workspace)
        image_id = self._id
        if image_id is None:
            resolved = resolve_image(self, client, workspace).verification
            if not resolved.valid:
                raise ImageBuildError(resolved.reason)
            image_id = resolved.image_id
        client.delete_image(workspace, image_id)

    def _definition(self, context_sha256: str | None = None) -> ImageDefinition:
        """The API definition of this image.

        Without `context_sha256`, an image with a build context uses the
        digest of its local archive.
        """
        fields: dict[str, Any] = {"architecture": self._architecture.value}
        if self._python_version is not None:
            release = normalize_python_version(self._python_version)
            fields["python_version"] = release.removeprefix("micromamba")
            if release.startswith("micromamba"):
                fields["micromamba"] = True
        if self._base is not None:
            fields["base_image"] = self._base
        if credentials := _registry_credentials(self._credentials):
            fields["base_image_credentials"] = credentials
        if self._python_packages:
            fields["python_packages"] = list(self._python_packages)
        agents = _shell_steps(agent_install_commands(self._agents, self._architecture))
        if steps := [*self._project_steps, *self._steps, *agents]:
            fields["steps"] = [
                step.model_dump(mode="json", exclude_defaults=True) for step in steps
            ]
        if self._env:
            fields["env"] = self._env
        if self._dockerfile is not None:
            fields["dockerfile"] = self._dockerfile
        if self._context is not None:
            fields["context"] = {"sha256": context_sha256 or self._context_archive().digest}
        if secrets := dedupe_names(self._secrets):
            fields["secrets"] = secrets
        if self._gpu:
            fields["gpu"] = self._gpu
        from lazycloud.contracts.api import ImageDefinition

        try:
            return ImageDefinition.model_validate(fields)
        except ValidationError as exc:
            raise ValueError(f"invalid image definition: {rejected_values(exc)}") from exc

    def _uploaded_definition(self, client: ApiClient, workspace: str) -> ImageDefinition:
        """The API definition, once the platform has the build context it names."""
        if self._context is None:
            return self._definition()
        context = self._context_archive()
        client.store_source(workspace, context.digest, context.data)
        return self._definition(context.digest)

    def _on(self, architecture: Architecture) -> Image:
        """This image for a machine of `architecture`.

        An image that names its architecture, or an image ID, is returned as
        it is; the server refuses it on a machine of another architecture.
        """
        if not self._follows_machine or architecture is self._architecture:
            return self
        image = copy.copy(self)
        image._architecture = architecture
        return image

    @classmethod
    def _without_python(cls) -> Self:
        image = cls()
        image._python_version = None
        return image

    def _with_agents(self, agents: Sequence[Agent]) -> Image:
        if not agents:
            return self
        if self._id is not None:
            raise ValueError(
                "agents cannot be installed in an image with an ID, which is already built; "
                "pass agents=[]"
            )
        image = copy.copy(self)
        image._agents = tuple(agents)
        return image

    def _context_archive(self) -> ImageBuildContext:
        from lazycloud.abstractions.image_project import project_context_files

        context = (self._context or Path()).expanduser().resolve()
        patterns = _inside_context(context, self._include)
        if any(
            step.kind in PROJECT_BUILD_STEP_KINDS for step in (*self._project_steps, *self._steps)
        ):
            files = project_context_files(context, patterns)
        else:
            files = _context_files(context, patterns)
        buffer = io.BytesIO()
        with zipfile.ZipFile(buffer, "w", compression=zipfile.ZIP_DEFLATED) as archive:
            for relative_path in files:
                source = context / relative_path
                _assert_safe_context_source(context, source)
                info = zipfile.ZipInfo(str(relative_path).replace("\\", "/"))
                info.date_time = (1980, 1, 1, 0, 0, 0)
                info.compress_type = zipfile.ZIP_DEFLATED
                info.external_attr = (source.stat().st_mode & 0o777) << 16
                with source.open("rb") as handle:
                    archive.writestr(info, handle.read())
        data = buffer.getvalue()
        return ImageBuildContext(digest=hashlib.sha256(data).hexdigest(), data=data)


def images(*, workspace: str | None = None) -> Iterator[ImageInfo]:
    """The images the workspace built or published, newest first."""
    from lazycloud.clients.api import pages
    from lazycloud.control import api_session

    client, selected = api_session(workspace)
    for page in pages(lambda cursor: client.list_images(selected, cursor=cursor)):
        yield from page.images


def _shell_steps(commands: Sequence[str]) -> tuple[ImageBuildStep, ...]:
    return tuple(
        ImageBuildStep(kind=ImageBuildStepKind.Shell, command=command) for command in commands
    )


def _package_steps(kind: ImageBuildStepKind, packages: Sequence[str]) -> tuple[ImageBuildStep, ...]:
    return tuple(ImageBuildStep(kind=kind, args=[package]) for package in packages)


def _python_packages(packages: Sequence[str] | str | Path) -> tuple[str, ...]:
    if not isinstance(packages, str | Path):
        return tuple(sanitize_python_packages(tuple(packages)))
    if not Path(packages).is_file():
        raise ValueError(
            f"there is no requirements file at {packages}; "
            "give a list of packages or the path of a requirements file"
        )
    return tuple(load_requirements_file(packages))


def _registry_credentials(credentials: ImageCredentials) -> dict[str, str]:
    given = (
        {name: value for name, value in credentials.items() if value}
        if isinstance(credentials, Mapping)
        else {}
    )
    result = dict(given)
    for name in credential_names(credentials):
        if name in given:
            continue
        if not (found := os.environ.get(name)):
            raise ConfigurationError(f"registry credential {name} is not in the environment")
        result[name] = found
    value = result.get(GOOGLE_CREDENTIALS, "").strip()
    if not value:
        return result
    if value.startswith("{"):
        serialized = value
    else:
        path = Path(value).expanduser()
        if not path.is_file():
            raise ValueError(f"GOOGLE_APPLICATION_CREDENTIALS file not found: {path}")
        serialized = path.read_text(encoding="utf-8")
    try:
        payload = TypeAdapter(dict[str, JsonValue]).validate_json(serialized)
    except ValueError as exc:
        raise ValueError("GOOGLE_APPLICATION_CREDENTIALS must contain valid JSON") from exc
    client_email = payload.get("client_email")
    private_key = payload.get("private_key")
    if (
        payload.get("type") != "service_account"
        or not isinstance(client_email, str)
        or not client_email
        or not isinstance(private_key, str)
        or not private_key
    ):
        raise ValueError("GOOGLE_APPLICATION_CREDENTIALS is not service-account JSON")
    result[GOOGLE_CREDENTIALS] = json.dumps(payload, sort_keys=True, separators=(",", ":"))
    return result


def _context_pattern(pattern: str) -> str:
    path = Path(pattern).as_posix()
    return "*" if path == "." else path


def _inside_context(context: Path, patterns: tuple[str, ...]) -> tuple[str, ...]:
    cleaned: list[str] = []
    for pattern in patterns:
        if (inside := path_within(pattern)) is None:
            raise ValueError(f'include "{pattern}" is outside the build context {context}')
        cleaned.append(inside)
    return tuple(cleaned)


def _context_files(context: Path, patterns: tuple[str, ...]) -> list[Path]:
    if not context.exists():
        msg = f"build context does not exist: {context}"
        raise FileNotFoundError(msg)
    selected_patterns = patterns or ("**/*",)
    files: set[Path] = set()
    for pattern in selected_patterns:
        for source in _matched_sources(context, pattern):
            _assert_safe_context_source(context, source)
            if source.is_dir():
                for path in source.rglob("*"):
                    _assert_safe_context_source(context, path)
                    if path.is_file() and not _ignored_context_path(path):
                        files.add(path.relative_to(context))
            elif source.is_file() and not _ignored_context_path(source):
                files.add(source.relative_to(context))
    return sorted(files)


def _matched_sources(context: Path, pattern: str) -> Iterator[Path]:
    candidate = context / pattern
    if candidate.exists() or candidate.is_symlink():
        return iter((candidate,))
    return (
        path
        for path in context.rglob("*")
        if pattern == "**/*" or fnmatch.fnmatch(str(path.relative_to(context)), pattern)
    )


def _assert_safe_context_source(context: Path, source: Path) -> None:
    try:
        relative = source.relative_to(context)
    except ValueError as exc:
        raise ValueError(f"unsafe build context path: {source}") from exc
    current = context
    for part in relative.parts:
        current = current / part
        if current.is_symlink():
            raise ValueError(f"build context symlinks are not allowed: {relative}")


def _ignored_context_path(path: Path) -> bool:
    parts = set(path.parts)
    ignored = {".git", ".venv", "__pycache__", ".pytest_cache", ".ruff_cache"}
    return bool(parts.intersection(ignored))


__all__ = ["BuiltImage", "Image", "ImageVerification", "images"]
