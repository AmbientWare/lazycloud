from __future__ import annotations

import shlex
import signal
from collections.abc import Sequence


def build_machine_join_command(
    command: str,
    *,
    background: bool,
    max_cpu: str | None = None,
    max_memory: str | None = None,
    max_gpus: int | None = None,
    gpu_ids: Sequence[str] | None = None,
    service_manager: str | None = None,
    service_name: str | None = None,
    state_dir: str | None = None,
) -> str:
    given: dict[str, str | int | None] = {
        "--service-manager": service_manager,
        "--service-name": service_name,
        "--state-dir": state_dir,
        "--max-cpu": max_cpu,
        "--max-memory": max_memory,
        "--max-gpus": max_gpus,
        "--gpu-ids": ",".join(gpu_ids) if gpu_ids else None,
    }
    flags = ["--background" if background else "--foreground"]
    for name, value in given.items():
        if value is not None:
            flags += [name, str(value)]
    return f"{command} {shlex.join(flags)}"


def agent_join_interrupted(exit_code: int) -> bool:
    return exit_code in (-signal.SIGINT, 128 + signal.SIGINT)
