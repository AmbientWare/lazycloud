from __future__ import annotations

from collections.abc import Sequence
from enum import StrEnum

GpuInput = str | Sequence[str] | None
"""What a caller may write for `gpu=`: one model, an ordered list, or nothing."""


class GpuType(StrEnum):
    """GPU models with scheduling and billing contracts, on the platform fleet or
    customer hardware, and `any` for whichever has capacity."""

    any = "any"
    T4 = "T4"
    A10G = "A10G"
    L4 = "L4"
    L40S = "L40S"
    A100_40 = "A100-40"
    RTXPro6000 = "RTXPro6000"
    H100 = "H100"


def gpu_preference(value: GpuInput) -> tuple[GpuType, ...]:
    if value is None:
        return ()
    entries = [value] if isinstance(value, str) else value
    preference = tuple(dict.fromkeys(_known(entry) for entry in entries))
    if GpuType.any in preference[:-1]:
        raise ValueError(
            "gpu: 'any' takes whatever has capacity, so nothing after it is reached; put it last"
        )
    return preference


def gpu_model(value: str) -> GpuType:
    model = _known(value)
    if model is GpuType.any:
        raise ValueError("gpu: a build runs on one GPU model, not 'any'")
    return model


def _known(value: str) -> GpuType:
    try:
        return GpuType(value)
    except ValueError:
        raise ValueError(f"gpu: {value!r} is not one of {', '.join(GpuType)}") from None


__all__ = ["GpuInput", "GpuType", "gpu_model", "gpu_preference"]
