from __future__ import annotations

import re
from typing import TYPE_CHECKING

if TYPE_CHECKING:
    from pydantic import ValidationError

_CODE_BOUNDARY = re.compile(r"(?<!^)(?=[A-Z])")


def domain_error_code(error_type: type[DomainError]) -> str:
    name = error_type.__name__.removesuffix("Error")
    return _CODE_BOUNDARY.sub("_", name).lower()


class DomainError(Exception):
    def __init__(self, message: str) -> None:
        super().__init__(message)
        self.message = message
        self.code = domain_error_code(type(self))


class InvalidInputError(DomainError):
    def __init__(self, message: str, *, lasting: bool = True) -> None:
        super().__init__(message)
        self.lasting = lasting


def rejected_values(error: ValidationError, *, within: str = "") -> str:
    problems: list[str] = []
    for item in error.errors(include_input=False):
        path = ".".join(str(step) for step in (within, *item["loc"]) if step != "")
        problems.append(f"{path}: {item['msg']}" if path else item["msg"])
    return "; ".join(problems)


__all__ = [
    "DomainError",
    "InvalidInputError",
    "domain_error_code",
    "rejected_values",
]
