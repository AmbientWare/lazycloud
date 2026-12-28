from __future__ import annotations

from dataclasses import dataclass
from importlib.metadata import version
from importlib.resources import files
from pathlib import Path

from pydantic import BaseModel, ConfigDict

from lazycloud.programs.languages import LANGUAGES, SdkRequirement

REPOSITORY_URL = "https://github.com/AmbientWare/lazycloud-examples"

_SHARED = "shared"


class ExampleManifest(BaseModel):
    model_config = ConfigDict(extra="forbid", frozen=True)

    description: str


@dataclass(frozen=True)
class ExampleProject:
    content: dict[str, bytes]

    @property
    def size_bytes(self) -> int:
        return sum(len(value) for value in self.content.values())


@dataclass(frozen=True)
class Example:
    name: str
    description: str
    projects: dict[str, ExampleProject]
    url: str


def examples_url() -> str:
    return f"{REPOSITORY_URL}/tree/v{version('lazycloud-client')}"


def example_catalog() -> dict[str, Example]:
    catalog: dict[str, Example] = {}
    root = files("lazycloud").joinpath("_examples")
    sdk_version = version("lazycloud-client")
    for directory in sorted(root.iterdir(), key=lambda entry: entry.name):
        if not directory.is_dir() or directory.name == _SHARED:
            continue
        manifest = ExampleManifest.model_validate_json(
            directory.joinpath("example.json").read_text(encoding="utf-8")
        )
        projects: dict[str, ExampleProject] = {}
        for name, language in LANGUAGES.items():
            if directory.joinpath(name).is_dir():
                content = _project_files(directory.name, name)
                content[language.sdk.path] = _pin_sdk(
                    directory.name, content[language.sdk.path], language.sdk, sdk_version
                )
                projects[name] = ExampleProject(content)
        catalog[directory.name] = Example(
            directory.name, manifest.description, projects, f"{examples_url()}/{directory.name}"
        )
    return catalog


def _project_files(example: str, language: str) -> dict[str, bytes]:
    result = bundled_files(f"_examples/{example}/{language}")
    for shared in (f"{_SHARED}/{language}", f"{example}/{_SHARED}"):
        if not files("lazycloud").joinpath("_examples", shared).is_dir():
            continue
        content = bundled_files(f"_examples/{shared}")
        if copies := result.keys() & content.keys():
            raise ValueError(f"example {example} has its own copy of a file in {shared}: {copies}")
        result.update(content)
    return result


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
