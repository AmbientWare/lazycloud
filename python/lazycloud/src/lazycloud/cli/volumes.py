from __future__ import annotations

import glob
from dataclasses import dataclass
from pathlib import Path, PurePosixPath
from typing import Annotated

import typer

from lazycloud._shared.paths import path_within
from lazycloud._shared.resources import binary_size
from lazycloud._terminal.cards import notice_card, result_card
from lazycloud._terminal.formatting import timestamp
from lazycloud.abstractions.volume import Volume, volumes
from lazycloud.cli.components.errors import ClientError
from lazycloud.cli.components.options import WorkspaceOption, YesOption
from lazycloud.cli.components.output import emit, emit_deleted, emit_list, table
from lazycloud.cli.components.prompts import confirm_destructive
from lazycloud.contracts.api import ErrorCode
from lazycloud.control import storage_client
from lazycloud.exceptions import ApiError

VOLUME_SCHEME = "lazycloud://"

volume_app = typer.Typer(help="Manage volumes and their files.")

_VOLUME_PATH = "A path in a volume, as my-volume/data/a.csv."
NameArgument = Annotated[str, typer.Argument(metavar="NAME", help="Name of the volume.")]
PathArgument = Annotated[str, typer.Argument(metavar="PATH", help=_VOLUME_PATH)]
_ONE_REMOTE = f"one side must be a volume path, written {VOLUME_SCHEME}my-volume/data"
_EITHER_SIDE = f"A local path, or a volume path as {VOLUME_SCHEME}my-volume/data."


@volume_app.command("list", help="List workspace volumes.")
def volume_list(
    ctx: typer.Context,
    workspace: WorkspaceOption = None,
) -> None:
    found = list(volumes(workspace=workspace))
    rows = [
        [
            item.name,
            binary_size(item.size_bytes) if item.size_measured_at else "not measured yet",
            timestamp(item.created_at),
        ]
        for item in found
    ]
    emit_list(ctx, found, table("Volumes", ["name", "size", "created"], rows))


@volume_app.command("create", help="Create a volume.")
def volume_create(
    ctx: typer.Context,
    name: NameArgument,
    workspace: WorkspaceOption = None,
) -> None:
    volume = storage_client(workspace).create_volume(name)
    emit(
        ctx,
        payload=volume.model_dump(mode="json"),
        view=notice_card(
            f"Created {volume.name}.",
            tone="success",
        ),
    )


@volume_app.command("delete", help="Delete a volume and its files.")
def volume_delete(
    ctx: typer.Context,
    name: NameArgument,
    yes: YesOption = False,
    workspace: WorkspaceOption = None,
) -> None:
    confirm_destructive(
        ctx,
        subject=f"volume delete `{name}`",
        consequence="Deleting this volume also removes its files.",
        yes=yes,
    )
    storage_client(workspace).delete_volume(name)
    emit_deleted(ctx, name, key="name")


@volume_app.command("ls", help="List files in a volume.")
def volume_ls(
    ctx: typer.Context,
    path: PathArgument,
    workspace: WorkspaceOption = None,
) -> None:
    selected = parse_remote_path(path)
    volume = Volume(selected.volume_name, workspace=workspace)
    entries = list(volume.files.list(selected.relative_path))
    total_size = sum(item.size_bytes for item in entries)
    rows = [
        [
            PurePosixPath(item.path).name + ("/" if item.is_dir else ""),
            "" if item.is_dir else binary_size(item.size_bytes),
            timestamp(item.modified_at) if item.modified_at is not None else "",
        ]
        for item in entries
    ]
    plural = "" if len(entries) == 1 else "s"
    emit_list(
        ctx,
        entries,
        table(
            "files",
            ["name", "size", "modified"],
            rows,
            title=f"{selected.full_path}, {len(entries)} item{plural}, {binary_size(total_size)}",
            empty=f"No files at {selected.full_path}.",
        ),
    )


@volume_app.command("cp", help="Copy files to or from a volume.")
def volume_cp(
    ctx: typer.Context,
    source: Annotated[str, typer.Argument(metavar="SOURCE", help=_EITHER_SIDE)],
    destination: Annotated[str, typer.Argument(metavar="DESTINATION", help=_EITHER_SIDE)],
    workspace: WorkspaceOption = None,
) -> None:
    source_remote = parse_remote_path_if_schemed(source)
    destination_remote = parse_remote_path_if_schemed(destination)
    if source_remote and destination_remote:
        raise typer.BadParameter("source and destination cannot both be remote paths")
    if source_remote:
        files = Volume(source_remote.volume_name, workspace=workspace).files
        if files.stat(source_remote.relative_path).is_dir:
            raise typer.BadParameter(
                f"{source_remote.full_path} is a directory; copy its files one at a time"
            )
        target = _download_destination(source_remote, destination)
        files.download(source_remote.relative_path, target)
        emit(
            ctx,
            payload={"source": source_remote.full_path, "destination": str(target)},
            view=result_card(
                {"saved to": str(target)},
                title="Download complete",
                tone="success",
            ),
        )
        return
    if destination_remote is None:
        if destination.startswith(("/", ".", "~")):
            raise typer.BadParameter(f"{source} and {destination} are both local; {_ONE_REMOTE}")
        destination_remote = parse_remote_path(destination)
    try:
        copied = _upload_to_remote(
            source, destination_remote, into_folder=destination.endswith("/"), workspace=workspace
        )
    except ApiError as exc:
        if exc.code is not ErrorCode.not_found:
            raise
        raise ClientError(
            f"there is no volume named {destination_remote.volume_name}",
            type="not_found",
            title="Volume not found",
            hint=f"`lazycloud volume create` makes one. For `volume cp`, {_ONE_REMOTE}.",
        ) from exc
    emit(
        ctx,
        payload={"source": source, "destination": destination_remote.full_path, "copied": copied},
        view=result_card(
            {"destination": destination_remote.full_path, "files": len(copied)},
            title="Upload complete",
            tone="success",
        ),
    )


@volume_app.command("mv", help="Move or rename a file in a volume.")
def volume_mv(
    ctx: typer.Context,
    source: Annotated[str, typer.Argument(metavar="SOURCE", help=_VOLUME_PATH)],
    destination: Annotated[str, typer.Argument(metavar="DESTINATION", help=_VOLUME_PATH)],
    workspace: WorkspaceOption = None,
) -> None:
    original = parse_remote_path(source)
    new = parse_remote_path(destination)
    if original.volume_name != new.volume_name:
        raise typer.BadParameter("volume mv requires paths in the same volume")
    moved = Volume(original.volume_name, workspace=workspace).files.move(
        original.relative_path, new.relative_path
    )
    emit(
        ctx,
        payload=moved.model_dump(mode="json"),
        view=notice_card(f"Moved to {moved.path}.", tone="success"),
    )


@volume_app.command("rm", help="Delete a file or directory from a volume.")
def volume_rm(
    ctx: typer.Context,
    path: PathArgument,
    yes: YesOption = False,
    workspace: WorkspaceOption = None,
) -> None:
    selected = parse_remote_path(path)
    confirm_destructive(
        ctx,
        subject=f"volume rm `{selected.full_path}`",
        consequence=f"This deletes {selected.full_path} and everything under it.",
        yes=yes,
    )
    deleted = Volume(selected.volume_name, workspace=workspace).files.delete(selected.relative_path)
    if not deleted:
        raise ClientError(
            f"no file or directory at {selected.full_path}",
            type="not_found",
            title="Path not found",
            hint=f"`lazycloud volume ls {selected.volume_name}` lists the volume's files.",
        )
    emit(
        ctx,
        payload=[{"path": item, "deleted": True} for item in deleted],
        view=notice_card(
            f"Deleted {len(deleted)} path{'s' if len(deleted) != 1 else ''}.",
            tone="success",
        ),
    )


@dataclass(frozen=True, slots=True)
class RemoteVolumePath:
    volume_name: str
    relative_path: str

    @property
    def full_path(self) -> str:
        if self.relative_path in {"", "."}:
            return self.volume_name
        return f"{self.volume_name}/{self.relative_path}"


def parse_remote_path(value: str) -> RemoteVolumePath:
    raw = value.removeprefix(VOLUME_SCHEME).lstrip("/")
    volume_name, separator, relative = raw.partition("/")
    if not volume_name:
        raise typer.BadParameter("remote volume path must include a volume name")
    if not separator:
        relative = "."
    return RemoteVolumePath(volume_name=volume_name, relative_path=_safe_relative_path(relative))


def parse_remote_path_if_schemed(value: str) -> RemoteVolumePath | None:
    if not value.startswith(VOLUME_SCHEME):
        return None
    return parse_remote_path(value)


def _upload_to_remote(
    source: str,
    destination: RemoteVolumePath,
    *,
    into_folder: bool,
    workspace: str | None,
) -> list[str]:
    matches = _local_matches(source)
    if not matches:
        raise typer.BadParameter(f"local path not found: {source}")
    copied: list[str] = []
    volume = Volume(destination.volume_name, workspace=workspace)
    for match in matches:
        by_name = (
            len(matches) > 1
            or destination.relative_path == "."
            or (into_folder and match.is_file())
        )
        target = PurePosixPath(destination.relative_path, match.name if by_name else "")
        for file in _files_of(match):
            path = str(PurePosixPath(target, file.relative_to(match)))
            volume.files.upload(file, path)
            copied.append(path)
    return copied


def _files_of(path: Path) -> list[Path]:
    if path.is_file():
        return [path]
    return sorted(item for item in path.rglob("*") if item.is_file())


def _local_matches(source: str) -> list[Path]:
    expanded = str(Path(source).expanduser())
    if glob.has_magic(expanded):
        return sorted(Path(item).resolve() for item in glob.glob(expanded, recursive=True))
    path = Path(expanded).resolve()
    return [path] if path.exists() else []


def _download_destination(source: RemoteVolumePath, destination: str) -> Path:
    path = Path(destination).expanduser()
    if destination.endswith("/") or (path.exists() and path.is_dir()):
        return path / PurePosixPath(source.relative_path).name
    return path


def _safe_relative_path(value: str) -> str:
    path = path_within(value)
    if path is None:
        raise typer.BadParameter(f"unsafe volume path: {value}")
    return path


__all__ = [
    "parse_remote_path",
    "parse_remote_path_if_schemed",
    "volume_app",
]
