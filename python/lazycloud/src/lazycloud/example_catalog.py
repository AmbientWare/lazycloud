from __future__ import annotations

from dataclasses import dataclass
from importlib.metadata import version
from importlib.resources import files
from pathlib import Path

from pydantic import BaseModel, ConfigDict, Field


class ExampleManifest(BaseModel):
    model_config = ConfigDict(extra="forbid", frozen=True)

    name: str = Field(pattern=r"^[a-z][a-z0-9-]*$")
    description: str


@dataclass(frozen=True)
class ExampleProject:
    """An example's files in one language, by path."""

    content: dict[str, bytes]

    @property
    def size_bytes(self) -> int:
        return sum(len(value) for value in self.content.values())


@dataclass(frozen=True)
class Example:
    """One thing to build, with a complete project in each language it comes in."""

    manifest: ExampleManifest
    projects: dict[str, ExampleProject]


@dataclass(frozen=True)
class SdkRequirement:
    """Where a language's project names the SDK, and how it names one version."""

    path: str
    unpinned: str
    pinned: str


SDK_REQUIREMENTS = {
    "python": SdkRequirement("pyproject.toml", '"lazycloud-client"', '"lazycloud-client=={}"'),
    "go": SdkRequirement(
        "go.mod",
        "github.com/AmbientWare/lazycloud-go v0.0.0",
        "github.com/AmbientWare/lazycloud-go v{}",
    ),
}


def example_catalog() -> dict[str, Example]:
    catalog: dict[str, Example] = {}
    root = files("lazycloud").joinpath("_examples")
    sdk_version = version("lazycloud-client")
    for directory in sorted(root.iterdir(), key=lambda entry: entry.name):
        if not directory.is_dir() or directory.name == "__pycache__":
            continue
        manifest = ExampleManifest.model_validate_json(
            directory.joinpath("example.json").read_text(encoding="utf-8")
        )
        if manifest.name in catalog:
            raise ValueError(f"duplicate example name: {manifest.name}")
        projects: dict[str, ExampleProject] = {}
        for language, requirement in SDK_REQUIREMENTS.items():
            if directory.joinpath(language).is_dir():
                content = bundled_files(f"_examples/{directory.name}/{language}")
                content[requirement.path] = _pin_sdk(
                    manifest.name, content[requirement.path], requirement, sdk_version
                )
                projects[language] = ExampleProject(content)
        catalog[manifest.name] = Example(manifest, projects)
    return catalog


def write_projects(projects: dict[Path, ExampleProject], *, force: bool = False) -> list[str]:
    destinations: dict[Path, bytes] = {}
    for target, project in projects.items():
        root = target.expanduser().resolve()
        for relative, content in project.content.items():
            destination = root / relative
            for path in (destination, *destination.parents):
                if path == root.parent:
                    break
                if path.is_symlink():
                    raise ValueError(f"refusing to write through symlink: {path}")
                if path != destination and path.exists() and not path.is_dir():
                    raise ValueError(f"not a directory: {path}")
            if destination.exists() and (not force or not destination.is_file()):
                raise ValueError(f"file already exists: {destination}")
            destinations[destination] = content
    for path, content in destinations.items():
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(content)
    return [str(path) for path in destinations]


def bundled_files(resource_path: str, prefix: str = "") -> dict[str, bytes]:
    directory = files("lazycloud").joinpath(resource_path)
    result: dict[str, bytes] = {}
    for entry in sorted(directory.iterdir(), key=lambda child: child.name):
        if entry.name == "__pycache__" or entry.name.endswith(".pyc"):
            continue
        name = f"{prefix}{entry.name}"
        if entry.is_dir():
            result.update(bundled_files(f"{resource_path}/{entry.name}", f"{name}/"))
        else:
            result[name] = entry.read_bytes()
    return result


def _pin_sdk(name: str, content: bytes, requirement: SdkRequirement, sdk_version: str) -> bytes:
    unpinned = requirement.unpinned.encode()
    if content.count(unpinned) != 1:
        raise ValueError(
            f"example {name} must list {requirement.unpinned} exactly once in {requirement.path}"
        )
    return content.replace(unpinned, requirement.pinned.format(sdk_version).encode())
