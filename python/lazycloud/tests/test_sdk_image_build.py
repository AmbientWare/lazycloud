from __future__ import annotations

import hashlib
import io
import zipfile
from pathlib import Path
from typing import Any

import pytest
from lazycloud.abstractions.image import ProjectImageOptions

from lazycloud import Image
from tests.api_server import (
    FakeApi,
    json_reply,
    serve_sources,
)
from tests.records import image_record

IMAGES = "/v1/workspaces/team/images"


@pytest.fixture
def images(fake_api: FakeApi) -> FakeApi:
    serve_sources(fake_api, set())
    fake_api.route("POST", f"{IMAGES}/resolve")(
        lambda _: json_reply({"image": image_record(ready=True)})
    )
    return fake_api


def _asked_for(api: FakeApi, image: Image) -> dict[str, Any]:
    assert image.verify().ready is True
    return api.calls("POST", f"{IMAGES}/resolve")[-1].json()


def _uploaded(api: FakeApi) -> list[str]:
    upload = api.calls("PUT", "/upload/.*")[-1]
    return zipfile.ZipFile(io.BytesIO(upload.body)).namelist()


def test_a_micromamba_environment_keeps_its_python_version_and_channels(
    tmp_path: Path, images: FakeApi
) -> None:
    environment = tmp_path / "environment.yml"
    environment.write_text(
        "channels: [conda-forge]\ndependencies:\n  - python=3.11\n  - numpy\n", encoding="utf-8"
    )

    definition = _asked_for(
        images,
        Image.from_micromamba(environment).add_micromamba_packages(
            ["scipy"], channels=["bioconda"]
        ),
    )

    assert definition["python_version"] == "3.11"
    assert definition["steps"] == [
        {"kind": "micromamba_environment", "args": ["environment.yml", "3.11"]},
        {"kind": "micromamba", "args": ["scipy"]},
        {"kind": "micromamba", "args": ["-c bioconda"]},
    ]
    assert definition["context"]["sha256"]


@pytest.mark.parametrize("kind", ["uv", "poetry", "pyproject", "micromamba"])
def test_a_projects_image_takes_every_other_option_and_installs_the_project_first(
    kind: str, tmp_path: Path, images: FakeApi
) -> None:
    _write_uv_project(tmp_path)
    (tmp_path / "poetry.lock").write_text("", encoding="utf-8")
    environment = tmp_path / "environment.yml"
    environment.write_text("dependencies: [numpy]\n", encoding="utf-8")
    options: ProjectImageOptions = {
        "base": "registry.example/base:1",
        "credentials": {"USERNAME": "user", "PASSWORD": "pass"},
        "include": ["src"],
        "python_version": "3.13",
        "python_packages": ["httpx", "rich"],
        "commands": ["echo 1", "echo 2"],
        "env": {"MODE": "test"},
        "secrets": ["TOKEN"],
        "docker": True,
        "gpu": "A10G",
        "architecture": "arm64",
    }
    match kind:
        case "uv":
            image, step = Image.from_uv(tmp_path, **options), "uv_project"
        case "poetry":
            image, step = Image.from_poetry(tmp_path, **options), "poetry_project"
        case "pyproject":
            image, step = Image.from_pyproject(tmp_path, **options), "pyproject"
        case _:
            image, step = Image.from_micromamba(environment, **options), "micromamba_environment"

    definition = _asked_for(images, image)

    assert "src/app.py" in _uploaded(images)
    del definition["context"]
    project = definition["steps"].pop(0)
    assert project["kind"] == step
    assert definition.pop("micromamba", False) is (kind == "micromamba")
    assert definition == {
        "base_image": "registry.example/base:1",
        "base_image_credentials": {"USERNAME": "user", "PASSWORD": "pass"},
        "python_version": "3.13",
        "steps": [
            {"kind": "pip", "args": ["httpx"]},
            {"kind": "pip", "args": ["rich"]},
            {"kind": "docker"},
            {"kind": "shell", "command": "echo 1"},
            {"kind": "shell", "command": "echo 2"},
        ],
        "env": {"MODE": "test"},
        "secrets": ["TOKEN"],
        "gpu": "A10G",
        "architecture": "arm64",
    }


def _write_uv_project(root: Path, *, members: tuple[str, ...] = (), others: str = "") -> None:
    root.mkdir(parents=True, exist_ok=True)
    (root / "pyproject.toml").write_text(
        "[project]\nname='demo'\nversion='0'\nrequires-python='>=3.12'\n",
        encoding="utf-8",
    )
    packages = ["[[package]]\nname = 'demo'\nsource = { virtual = '.' }\n"]
    for member in members:
        name = Path(member).name
        packages.append(f"[[package]]\nname = '{name}'\nsource = {{ editable = '{member}' }}\n")
    (root / "uv.lock").write_text(
        "version = 1\n" + "\n".join([*packages, others]), encoding="utf-8"
    )
    (root / "src").mkdir(exist_ok=True)
    (root / "src" / "app.py").write_text("VALUE = 1\n", encoding="utf-8")


def test_an_image_context_holds_only_manifests_and_members_inside_the_root_uploaded_once(
    tmp_path: Path, images: FakeApi
) -> None:
    root = tmp_path / "root"
    vendored = """
[[package]]
name = "vendored"
source = { path = "wheels/vendored-1.0-py3-none-any.whl" }

[[package]]
name = "found"
source = { registry = "links" }

[[package]]
name = "public"
source = { registry = "https://pypi.org/simple" }
"""
    _write_uv_project(root, members=("packages/member",), others=vendored)
    for wheel in ("wheels/vendored-1.0-py3-none-any.whl", "links/found-1.0-py3-none-any.whl"):
        (root / wheel).parent.mkdir()
        (root / wheel).write_bytes(b"wheel")
    member = root / "packages" / "member"
    member.mkdir(parents=True)
    (member / "pyproject.toml").write_text("[project]\nname='member'\n", encoding="utf-8")
    (member / "member.py").write_text("VALUE = 1\n", encoding="utf-8")
    (member / ".lazycloudignore").write_text("scratch/\n", encoding="utf-8")
    (member / "scratch").mkdir()
    (member / "scratch" / "big.bin").write_bytes(b"\0" * 16)
    image = Image.from_uv(root)

    before = _asked_for(images, image)
    again = _asked_for(images, image)

    (upload,) = images.calls("PUT", "/upload/.*")
    sha = upload.path.rsplit("/", 1)[1]
    assert hashlib.sha256(upload.body).hexdigest() == sha
    assert sorted(zipfile.ZipFile(io.BytesIO(upload.body)).namelist()) == [
        "links/found-1.0-py3-none-any.whl",
        "packages/member/member.py",
        "packages/member/pyproject.toml",
        "pyproject.toml",
        "uv.lock",
        "wheels/vendored-1.0-py3-none-any.whl",
    ]
    assert [before["context"], again["context"]] == [{"sha256": sha}] * 2

    (root / "src" / "app.py").write_text("VALUE = 2\n", encoding="utf-8")
    (root / "notes.md").write_text("scratch\n", encoding="utf-8")
    assert _asked_for(images, Image.from_uv(root)) == before, "a source edit rebuilds the image"
    with (root / "uv.lock").open("a", encoding="utf-8") as lock:
        lock.write("\n[[package]]\nname = 'httpx'\n")
    assert _asked_for(images, Image.from_uv(root))["context"] != before["context"]

    outside = tmp_path / "outside"
    _write_uv_project(outside, members=("../root/packages/member",))
    with pytest.raises(ValueError, match="outside the project root"):
        Image.from_uv(outside)

    context = tmp_path / "context"
    context.mkdir()
    secret = tmp_path / "outside-secret.txt"
    secret.write_text("must not be uploaded", encoding="utf-8")
    (context / "Dockerfile").write_text("FROM python:3.12-slim\n", encoding="utf-8")
    (context / "secret.txt").symlink_to(secret)
    with pytest.raises(ValueError, match="symlink"):
        Image(dockerfile=context / "Dockerfile", context_dir=context).verify()
