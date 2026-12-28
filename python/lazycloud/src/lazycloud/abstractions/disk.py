from __future__ import annotations

from collections.abc import Iterable, Iterator
from dataclasses import dataclass, field
from typing import TYPE_CHECKING

from lazycloud._shared.disks import (
    DISK_ROOT_MOUNT_PATH,
    parse_disk_size_bytes,
    validate_disk_mount_path,
    validate_disk_name,
)
from lazycloud.control import resolve_control_client_config, storage_client

if TYPE_CHECKING:
    from lazycloud.clients.storage import StorageClient
    from lazycloud.contracts.api import DiskMountSpec
    from lazycloud.results import DiskInfo


@dataclass(frozen=True, slots=True)
class Disk:
    """A durable disk, named in the workspace, that a pod keeps across restarts.

    Mounted at ``/`` it holds the pod's whole writable root: installed packages,
    home directories and working trees all survive a stop, a redeploy, or a move
    to another machine. One container writes a disk at a time. Sizes run from
    1Gi to 1Ti in whole 4096-byte blocks.
    """

    name: str
    size: str = "50Gi"
    mount_path: str = DISK_ROOT_MOUNT_PATH
    workspace: str | None = field(default=None, kw_only=True)

    def delete(self) -> None:
        """Delete this disk and everything written to it; refused while a container holds it."""
        _storage(self.workspace).delete_disk(self.name)

    def _mount(self) -> DiskMountSpec:
        from lazycloud.contracts.api import DiskMountSpec

        return DiskMountSpec(
            name=validate_disk_name(self.name),
            size_bytes=parse_disk_size_bytes(self.size),
            mount_path=validate_disk_mount_path(self.mount_path),
        )


def disks(*, workspace: str | None = None) -> Iterator[DiskInfo]:
    """Every disk in the workspace, by name."""
    from lazycloud.clients.api import pages

    client = _storage(workspace)
    for page in pages(lambda cursor: client.list_disks(cursor=cursor)):
        yield from page.disks


def disk_mounts(disks: Iterable[Disk]) -> list[DiskMountSpec]:
    return [disk._mount() for disk in disks]


def _storage(workspace: str | None) -> StorageClient:
    return storage_client(resolve_control_client_config(workspace=workspace))


__all__ = ["Disk", "disk_mounts", "disks"]
