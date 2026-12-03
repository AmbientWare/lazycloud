from __future__ import annotations

from dataclasses import dataclass
from typing import Generic, TypeVar

CpuRequest = int | float | tuple[int | float, int | float] | list[int | float]
"""CPUs to reserve, or a `(reserve, throttle at)` pair. One CPU is one physical core."""

MemoryRequest = str | int | tuple[str | int, str | int] | list[str | int]
"""Memory to reserve, or a `(reserve, kill at)` pair."""

AmountT = TypeVar("AmountT", bound=str | int | float)
ParsedT = TypeVar("ParsedT", bound=str | int | float)

DEFAULT_CPU = 0.125
DEFAULT_FUNCTION_AUTHORIZED = True
DEFAULT_FUNCTION_MEMORY = "128Mi"
DEFAULT_FUNCTION_RETRIES = 3
DEFAULT_FUNCTION_TIMEOUT_SECONDS = 3600
DEFAULT_POD_CPU = 1.0
DEFAULT_HTTP_MEMORY = "128Mi"
DEFAULT_WORKLOAD_PREEMPTIBLE = True


@dataclass(frozen=True, slots=True)
class RequestAndLimit(Generic[AmountT]):
    request: AmountT
    limit: AmountT | None = None

    @staticmethod
    def parse(
        value: ParsedT | tuple[ParsedT, ParsedT] | list[ParsedT],
    ) -> RequestAndLimit[ParsedT]:
        if isinstance(value, tuple | list):
            if len(value) != 2:
                raise ValueError("a resource pair states exactly a request and a limit")
            return RequestAndLimit(value[0], value[1])
        return RequestAndLimit(value)


__all__ = [
    "DEFAULT_CPU",
    "DEFAULT_FUNCTION_AUTHORIZED",
    "DEFAULT_FUNCTION_MEMORY",
    "DEFAULT_FUNCTION_RETRIES",
    "DEFAULT_FUNCTION_TIMEOUT_SECONDS",
    "DEFAULT_HTTP_MEMORY",
    "DEFAULT_POD_CPU",
    "DEFAULT_WORKLOAD_PREEMPTIBLE",
    "CpuRequest",
    "MemoryRequest",
    "RequestAndLimit",
]
