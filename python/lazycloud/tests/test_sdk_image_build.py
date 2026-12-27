from __future__ import annotations

import hashlib
import io
import zipfile
from pathlib import Path
from typing import Any

import pytest

from lazycloud import Image, LinuxArchitecture
from tests.api_server import (
    FakeApi,
    json_reply,
    serve_sources,
)
from tests.records import IMAGE_ID, image_record

IMAGES = "/v1/workspaces/team/images"


def _definition(image: Image, env: dict[str, str] | None = None) -> dict[str, Any]:
    return image.definition(env=env or {}).model_dump(mode="json", exclude_unset=True)


def test_an_image_definition_maps_every_authoring_option(
    tmp_path: Path,
) -> None:
    assert _definition(Image(python_version="python3.11"))["python_version"] == "3.11"
    assert _definition(Image(python_version="3.12.11"))["python_version"] == "3.12.11"
    arm = Image(architecture=LinuxArchitecture.Arm64)
    assert _definition(arm)["architecture"] == "arm64"

    image = (
        Image(
            python_version="3.11",
            commands=["echo base"],
            base_image="ghcr.io/team/worker:latest",
            base_image_creds={"GITHUB_USERNAME": "bot", "GITHUB_TOKEN": "gh-token-value"},
        )
        .add_python_packages(["httpx >= 0.27"])
        .add_commands(["python -m compileall /workspace"])
        .with_envs(["MODE=test", "EMPTY=", "QUERY=a=b"])
        .with_secrets(["API_TOKEN", "API_TOKEN"])
        .build_with_gpu("A10G")
    )

    assert _definition(image) == {
        "python_version": "3.11",
        "architecture": "amd64",
        "base_image": "ghcr.io/team/worker:latest",
        "base_image_credentials": {"GITHUB_USERNAME": "bot", "GITHUB_TOKEN": "gh-token-value"},
        "steps": [
            {"kind": "pip", "args": ["httpx>=0.27"]},
            {"kind": "shell", "command": "python -m compileall /workspace"},
        ],
        "commands": ["echo base"],
        "env": {"MODE": "test", "EMPTY": "", "QUERY": "a=b"},
        "secrets": ["API_TOKEN"],
        "gpu": "A10G",
    }

    environment = tmp_path / "environment.yml"
    environment.write_text(
        "channels: [conda-forge]\ndependencies:\n  - python=3.11\n  - numpy\n", encoding="utf-8"
    )
    image = Image.from_micromamba(environment).add_micromamba_packages(
        ["scipy"], channels=["bioconda"]
    )

    definition = _definition(image)

    assert definition["python_version"] == "3.11"
    assert definition["micromamba"] is True
    assert definition["steps"] == [
        {"kind": "micromamba_environment", "args": ["environment.yml", "3.11"]},
        {"kind": "micromamba", "args": ["scipy"]},
        {"kind": "micromamba", "args": ["-c bioconda"]},
    ]
    assert len(definition["context"]["sha256"]) == 64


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
    tmp_path: Path, fake_api: FakeApi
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
    serve_sources(fake_api, set())
    fake_api.route("POST", f"{IMAGES}/resolve")(
        lambda _: json_reply({"image": image_record(ready=True)})
    )
    image = Image.from_uv(root)
    before = _definition(image)

    assert image.verify().exists is True
    assert image.verify().exists is True

    (upload,) = fake_api.calls("PUT", "/upload/.*")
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
    resolves = fake_api.calls("POST", f"{IMAGES}/resolve")
    assert [request.json()["context"] for request in resolves] == [{"sha256": sha}] * 2

    (root / "src" / "app.py").write_text("VALUE = 2\n", encoding="utf-8")
    (root / "notes.md").write_text("scratch\n", encoding="utf-8")
    assert _definition(Image.from_uv(root)) == before, "a source edit rebuilds the image"
    with (root / "uv.lock").open("a", encoding="utf-8") as lock:
        lock.write("\n[[package]]\nname = 'httpx'\n")
    assert _definition(Image.from_uv(root))["context"] != before["context"]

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
    dockerfile = context / "Dockerfile"
    with pytest.raises(ValueError, match="symlink"):
        Image.from_dockerfile(dockerfile, context_dir=context).definition()
    (context / "secret.txt").unlink()
    with pytest.raises(ValueError, match="outside the build context"):
        Image.from_dockerfile(dockerfile, context_dir=context).add_local_path(
            "../*.txt"
        ).definition()


def test_an_image_made_from_a_definition_is_deleted_by_the_id_it_resolves_to(
    fake_api: FakeApi,
) -> None:
    fake_api.route("POST", f"{IMAGES}/resolve")(
        lambda request: json_reply({"image": image_record(ready=True)})
    )
    fake_api.route("DELETE", f"{IMAGES}/img_[0-9a-f]+")(lambda request: (204, {}, b""))
    saved = "img_" + "5" * 24

    Image().add_python_packages(["numpy"]).delete()
    Image.from_id(saved).delete()

    deleted = [request.path for request in fake_api.calls("DELETE", f"{IMAGES}/img_[0-9a-f]+")]
    assert deleted == [f"{IMAGES}/{IMAGE_ID}", f"{IMAGES}/{saved}"]
