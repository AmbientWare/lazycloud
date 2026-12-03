from __future__ import annotations

import re

_CODE_BOUNDARY = re.compile(r"(?<!^)(?=[A-Z])")


def domain_error_code(error_type: type[DomainError]) -> str:
    name = error_type.__name__.removesuffix("Error")
    return _CODE_BOUNDARY.sub("_", name).lower()


class DomainError(Exception):
    def __init__(self, message: str, *, code: str = "") -> None:
        super().__init__(message)
        self.message = message
        self.code = code or domain_error_code(type(self))


class InvalidInputError(DomainError):
    pass


__all__ = [
    "DomainError",
    "InvalidInputError",
    "domain_error_code",
]
