from __future__ import annotations

from lazycloud.clients.workloads import WorkloadsClient
from lazycloud.contracts.api import (
    ErrorCode,
    FilesystemImageState,
    MemorySnapshot,
    MemorySnapshotState,
)
from lazycloud.exceptions import ApiError
from lazycloud.session.task import retry_transient

WAIT_SECONDS = 60


def save_snapshot(client: WorkloadsClient, container_id: str) -> MemorySnapshot:
    snapshot = client.snapshot(container_id)
    snapshot_id = snapshot.id
    while snapshot.state is MemorySnapshotState.pending:
        snapshot = retry_transient(
            lambda: client.get_snapshot(snapshot_id, wait_seconds=WAIT_SECONDS)
        )
    if snapshot.state is MemorySnapshotState.failed:
        raise _failed("the snapshot failed", snapshot.failure)
    return snapshot


def save_image(client: WorkloadsClient, container_id: str) -> str:
    published = client.create_filesystem_image(container_id)
    publish_id = published.id
    while published.state is FilesystemImageState.publishing:
        published = retry_transient(
            lambda: client.get_filesystem_image(publish_id, wait_seconds=WAIT_SECONDS)
        )
    if published.image_id is None:
        raise _failed("publishing the filesystem failed", published.failure)
    return published.image_id


def _failed(what: str, failure: str | None) -> ApiError:
    return ApiError(
        status_code=409,
        code=ErrorCode.conflict,
        message=f"{what}: {failure or 'no reason was recorded'}",
    )


__all__ = ["save_image", "save_snapshot"]
