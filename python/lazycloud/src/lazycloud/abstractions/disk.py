from __future__ import annotations

from collections.abc import Iterable, Iterator
from dataclasses import dataclass, field
from typing import TYPE_CHECKING

from lazycloud._shared.disks import (
    parse_disk_size_bytes,
    validate_disk_mount_path,
    validate_disk_name,
)
from lazycloud.control import storage_client

if TYPE_CHECKING:
    from lazycloud.contracts.api import DiskMountSpec
    from lazycloud.results import DiskInfo


@dataclass(frozen=True, slots=True)
class Disk:
    """A durable disk, named in the workspace, that a pod or devbox mounts.

    What is written to it outlasts a stop, a redeploy and a move to another
    machine. One container writes a disk at a time. Sizes run from 1Gi to 1Ti in
    whole 4096-byte blocks.

    ```python
    from lazycloud import App, Disk, Image

    app = App("tools")

    server = app.pod(
        "files",
        image=Image(python_version="3.12"),
        command=["python", "-m", "http.server", "8080", "-d", "/disks/files"],
        ports={"http": 8080},
        disks=[Disk("files", size="20Gi")],
    )
    ```
    """

    name: str
    size: str = "50Gi"
    mount_path: str | None = None
    """Where it is mounted, ``/disks/<name>`` when unset."""
    workspace: str | None = field(default=None, kw_only=True)

    def delete(self) -> None:
        """Delete this disk and everything written to it; refused while a container holds it."""
        storage_client(self.workspace).delete_disk(self.name)

    def _mount(self) -> DiskMountSpec:
        from lazycloud.contracts.api import DiskMountSpec

        return DiskMountSpec(
            name=validate_disk_name(self.name),
            size_bytes=parse_disk_size_bytes(self.size),
            mount_path=validate_disk_mount_path(self.mount_path or f"/disks/{self.name}"),
        )


def disks(*, workspace: str | None = None) -> Iterator[DiskInfo]:
    """Every disk in the workspace, by name."""
    from lazycloud.clients.api import pages

    client = storage_client(workspace)
    for page in pages(lambda cursor: client.list_disks(cursor=cursor)):
        yield from page.disks


def disk_mounts(disks: Iterable[Disk]) -> list[DiskMountSpec]:
    return [disk._mount() for disk in disks]


__all__ = ["Disk", "disk_mounts", "disks"]
