from __future__ import annotations

import json

NOW = "2026-09-30T12:00:00Z"
IMAGE_ID = "img_0123456789abcdef01234567"
RELEASE_ID = "0192f0a0-0000-7000-8000-000000000002"
APP_ID = "0192f0a0-0000-7000-8000-000000000001"


def record_id(index: int) -> str:
    return f"0192f0a0-0000-7000-8000-{index:012d}"


def image_record(
    *,
    ready: bool,
    python_version: str | None = "3.12",
    architecture: str = "amd64",
    image_id: str = IMAGE_ID,
    kind: str = "built",
) -> dict[str, object]:
    record: dict[str, object] = {
        "id": image_id,
        "kind": kind,
        "architecture": architecture,
        "ready": ready,
        "created_at": NOW,
    }
    if python_version is not None:
        record["python_version"] = python_version
    return record


def process_record(**extra: object) -> dict[str, object]:
    return {
        "process_id": "p",
        "pid": 7,
        "command": "sleep 60",
        "running": False,
        "exit_code": 0,
        "stdout": "",
        "stderr": "",
        "stdout_truncated": False,
        "stderr_truncated": False,
        "started_at": NOW,
        **extra,
    }


def machine_record(machine_id: str, name: str, **extra: object) -> dict[str, object]:
    return {
        "id": machine_id,
        "name": name,
        "workspaces": ["dev", "team"],
        "placement": f"machine:{machine_id}",
        "provider": "agent",
        "lifecycle": "ready",
        "lifecycle_message": "",
        "lifecycle_at": NOW,
        "cpu_millis": 8000,
        "memory_mib": 32768,
        "gpu": "",
        "gpu_count": 0,
        "connected": True,
        "schedulable": True,
        "capacity_state": "available",
        "capacity_reason": "",
        "preflight_checks": [],
        "remediation": [],
        "agent_version": "1.0.0",
        "created_at": NOW,
        "updated_at": NOW,
        **extra,
    }


def app_record(
    app_id: str, *, name: str = "reports", state: str = "active", workloads: int = 1
) -> dict[str, object]:
    return {
        "id": app_id,
        "name": name,
        "state": state,
        "workloads": workloads,
        "running_containers": 0,
        "created_at": NOW,
    }


def workload_record(workload_id: str, name: str, **extra: object) -> dict[str, object]:
    return {
        "id": workload_id,
        "app": "reports",
        "name": name,
        "kind": "function",
        "state": "active",
        "running_containers": 0,
        "version": 1,
        "release_id": RELEASE_ID,
        "created_at": NOW,
        **extra,
    }


def task_record(task_id: str, status: str = "queued", **extra: object) -> dict[str, object]:
    return {
        "id": task_id,
        "app": "reports",
        "function": "summarize_sales",
        "release_id": RELEASE_ID,
        "root_task_id": task_id,
        "status": status,
        "attempts": 0 if status == "queued" else 1,
        "max_attempts": 1,
        "preemptions": 0,
        "created_at": NOW,
        **extra,
    }


def container_record(
    container_id: str, release_id: str, state: str = "stopped", **extra: object
) -> dict[str, object]:
    return {
        "id": container_id,
        "app": "reports",
        "name": "summarize_sales",
        "release_id": release_id,
        "version": 3,
        "state": state,
        "slots": 1,
        "running_tasks": 0,
        "cpu_millis": 250,
        "memory_mib": 512,
        "created_at": NOW,
        **extra,
    }


def log_record(task_id: str, number: int, data: str, stream: str = "stdout") -> dict[str, object]:
    return {
        "id": number,
        "task_id": task_id,
        "container_id": record_id(3),
        "attempt": 1,
        "stream": stream,
        "data": data,
        "time": NOW,
    }


def ndjson(*records: object) -> bytes:
    return b"".join(json.dumps(record).encode() + b"\n" for record in records)
