"""The SDK's names for what the platform answers with."""

from __future__ import annotations

from dataclasses import dataclass
from datetime import datetime
from uuid import UUID

from lazycloud.contracts.api import App as AppInfo
from lazycloud.contracts.api import (
    AppState,
    CompletedPart,
    ContainerLogEntry,
    ContainerPurpose,
    ContainerState,
    DatabaseBackup,
    DatabaseDeletion,
    DatabaseEngine,
    DatabaseEngineOption,
    DatabaseMode,
    DatabaseNode,
    DatabaseNodeRole,
    DatabaseOptions,
    DatabasePhase,
    DatabaseSize,
    DatabaseStatus,
    DatabaseStatusReason,
    DatabaseSyncState,
    DatabaseUnavailableReason,
    DatabaseVolume,
    DatabaseVolumeAutoGrow,
    DatabaseVolumeOptions,
    Deployment,
    DeploymentPlan,
    DeploymentPlanItem,
    DiskFailure,
    DiskOperation,
    DiskStatus,
    ErrorCode,
    FailureKind,
    FileMatch,
    FileMatches,
    ImageKind,
    MultipartUpload,
    PodRole,
    PresignedUrl,
    Release,
    ReplacedFiles,
    SandboxCreatedBucket,
    SandboxStats,
    SandboxStatus,
    Scaling,
    StopReason,
    TaskFailure,
    TaskStatus,
    UploadPart,
    VolumeFile,
    WorkloadKind,
    WorkloadRef,
    WorkloadState,
)
from lazycloud.contracts.api import Artifact as ArtifactInfo
from lazycloud.contracts.api import Container as ContainerInfo
from lazycloud.contracts.api import ContainerFile as FileInfo
from lazycloud.contracts.api import Database as DatabaseInfo
from lazycloud.contracts.api import DatabaseBackupKind as BackupKind
from lazycloud.contracts.api import DatabaseBackupState as BackupState
from lazycloud.contracts.api import DatabaseCredential as DatabaseCredentialInfo
from lazycloud.contracts.api import DatabaseCredentialAccess as Access
from lazycloud.contracts.api import DatabaseCredentialRotation as CredentialRotation
from lazycloud.contracts.api import DatabaseCredentialSecret as CredentialSecret
from lazycloud.contracts.api import DatabaseCredentialSecretHolds as CredentialSecretHolds
from lazycloud.contracts.api import DatabaseCredentialState as CredentialState
from lazycloud.contracts.api import DeploymentGate as RefusalGate
from lazycloud.contracts.api import DeploymentPlanAction as PlanAction
from lazycloud.contracts.api import DeploymentRefusal as Refusal
from lazycloud.contracts.api import Disk as DiskInfo
from lazycloud.contracts.api import Image as ImageInfo
from lazycloud.contracts.api import LogEntry as TaskLogEntry
from lazycloud.contracts.api import Method as PresignMethod
from lazycloud.contracts.api import Process as ProcessInfo
from lazycloud.contracts.api import Sandbox as SandboxInfo
from lazycloud.contracts.api import Secret as SecretInfo
from lazycloud.contracts.api import State as ArtifactState
from lazycloud.contracts.api import Stream as LogStream
from lazycloud.contracts.api import Task as TaskInfo
from lazycloud.contracts.api import TaskPendingProgress as TaskPending
from lazycloud.contracts.api import TaskPendingReason as PendingReason
from lazycloud.contracts.api import Volume as VolumeInfo
from lazycloud.contracts.api import Workload as WorkloadInfo


@dataclass(frozen=True, slots=True)
class Network:
    """What a sandbox may connect to: `allow_list` holds the CIDR ranges that stay open."""

    block_network: bool
    allow_list: list[str]


@dataclass(frozen=True, slots=True)
class LogEntry:
    """One line of a log. Only a task's own lines name the task and its attempt."""

    id: int
    stream: LogStream
    data: str
    time: datetime
    task_id: UUID | None = None
    attempt: int | None = None


def log_entry(entry: TaskLogEntry | ContainerLogEntry) -> LogEntry:
    task = entry if isinstance(entry, TaskLogEntry) else None
    return LogEntry(
        id=entry.id,
        stream=entry.stream,
        data=entry.data,
        time=entry.time,
        task_id=task.task_id if task else None,
        attempt=task.attempt if task else None,
    )


__all__ = [
    "Access",
    "AppInfo",
    "AppState",
    "ArtifactInfo",
    "ArtifactState",
    "BackupKind",
    "BackupState",
    "CompletedPart",
    "ContainerInfo",
    "ContainerPurpose",
    "ContainerState",
    "CredentialRotation",
    "CredentialSecret",
    "CredentialSecretHolds",
    "CredentialState",
    "DatabaseBackup",
    "DatabaseCredentialInfo",
    "DatabaseDeletion",
    "DatabaseEngine",
    "DatabaseEngineOption",
    "DatabaseInfo",
    "DatabaseMode",
    "DatabaseNode",
    "DatabaseNodeRole",
    "DatabaseOptions",
    "DatabasePhase",
    "DatabaseSize",
    "DatabaseStatus",
    "DatabaseStatusReason",
    "DatabaseSyncState",
    "DatabaseUnavailableReason",
    "DatabaseVolume",
    "DatabaseVolumeAutoGrow",
    "DatabaseVolumeOptions",
    "Deployment",
    "DeploymentPlan",
    "DeploymentPlanItem",
    "DiskFailure",
    "DiskInfo",
    "DiskOperation",
    "DiskStatus",
    "ErrorCode",
    "FailureKind",
    "FileInfo",
    "FileMatch",
    "FileMatches",
    "ImageInfo",
    "ImageKind",
    "LogEntry",
    "LogStream",
    "MultipartUpload",
    "Network",
    "PendingReason",
    "PlanAction",
    "PodRole",
    "PresignMethod",
    "PresignedUrl",
    "ProcessInfo",
    "Refusal",
    "RefusalGate",
    "Release",
    "ReplacedFiles",
    "SandboxCreatedBucket",
    "SandboxInfo",
    "SandboxStats",
    "SandboxStatus",
    "Scaling",
    "SecretInfo",
    "StopReason",
    "TaskFailure",
    "TaskInfo",
    "TaskPending",
    "TaskStatus",
    "UploadPart",
    "VolumeFile",
    "VolumeInfo",
    "WorkloadInfo",
    "WorkloadKind",
    "WorkloadRef",
    "WorkloadState",
    "log_entry",
]
