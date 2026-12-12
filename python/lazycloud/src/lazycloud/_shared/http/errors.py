from __future__ import annotations

import json

from pydantic import ValidationError

from lazycloud._shared.http.base import HttpModel


class ErrorResponse(HttpModel):
    detail: str
    code: str = ""


class HttpApiError(RuntimeError):
    def __init__(
        self,
        message: str,
        *,
        status_code: int,
        error: ErrorResponse | None = None,
    ) -> None:
        super().__init__(message)
        self.status_code = status_code
        self.error = error

    @property
    def detail(self) -> str | None:
        return self.error.detail if self.error is not None else None

    @property
    def code(self) -> str:
        return self.error.code if self.error is not None else ""


def http_api_error_from_body(
    status_code: int,
    raw: str,
    *,
    fallback: str | None = None,
) -> HttpApiError:
    if raw:
        from lazycloud.contracts.api import Error

        try:
            refusal = Error.model_validate_json(raw)
        except ValidationError:
            pass
        else:
            error = ErrorResponse(detail=refusal.message, code=refusal.code.value)
            return HttpApiError(error.detail, status_code=status_code, error=error)
        try:
            error = ErrorResponse.model_validate(json.loads(raw))
            return HttpApiError(error.detail, status_code=status_code, error=error)
        except (json.JSONDecodeError, ValueError):
            pass
    message = raw or fallback or f"HTTP {status_code}"
    return HttpApiError(message, status_code=status_code, error=None)


__all__ = [
    "ErrorResponse",
    "HttpApiError",
    "http_api_error_from_body",
]
