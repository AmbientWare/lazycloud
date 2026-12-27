from __future__ import annotations

import json
import os
import re
import urllib.error
import urllib.parse
from collections.abc import Callable
from dataclasses import dataclass

import typer
from pydantic import JsonValue
from rich.console import Console
from rich.text import Text
from typer import _click as click

from lazycloud._shared.app_identity import ENV_PREFIX
from lazycloud._shared.errors import InvalidInputError
from lazycloud._shared.http.errors import HttpApiError
from lazycloud._terminal import theme
from lazycloud._terminal.cards import card
from lazycloud._terminal.formatting import label
from lazycloud._terminal.streams import error_console
from lazycloud.cli.components.output import print_json_line
from lazycloud.clients.api import ApiConnectionError, ApiError
from lazycloud.clients.storage import LocalFileChangedError, StorageTransferError
from lazycloud.contracts.api import DeploymentRefusal
from lazycloud.exceptions import (
    AmbiguousDeploymentError,
    ConfigurationError,
    DeploymentNotFoundError,
    FunctionNotDeployedError,
    FunctionOperationError,
    ProgramError,
    RemoteTaskError,
    SdkError,
    TaskCancelledError,
    TaskNotFoundError,
    UnsupportedFeatureError,
    WorkspaceNotFoundError,
)
from lazycloud.json_contracts import parse_json_value
from lazycloud.session.deployment import (
    DeploymentOperationError,
    DeploymentRefusedError,
    ImageBuildError,
)

_TOKEN_PATTERN = re.compile(r"\b(?:rt|lc)_[A-Za-z0-9_-]{8,}\b")
_BEARER_PATTERN = re.compile(r"(Bearer\s+)([A-Za-z0-9._~+/=-]{12,})", re.IGNORECASE)
_MAX_BODY_MESSAGE_CHARS = 400
_TRUNCATED_MESSAGE_MARKER = " ... [truncated] ... "
CLIENT_CLI_NAME = "lazycloud"


@dataclass(frozen=True, slots=True)
class ClientErrorDetails:
    type: str
    title: str
    message: str
    hint: str = ""
    exit_code: int = 1
    refusals: tuple[DeploymentRefusal, ...] = ()

    def model_dump(self) -> dict[str, object]:
        payload: dict[str, object] = {
            "type": self.type,
            "message": self.message,
        }
        if self.hint:
            payload["hint"] = self.hint
        if self.refusals:
            payload["refusals"] = [item.model_dump(mode="json") for item in self.refusals]
        return {"error": payload}


class ClientError(RuntimeError):
    def __init__(
        self,
        message: str,
        *,
        type: str = "command_failed",
        title: str = "Command failed",
        hint: str = "",
        exit_code: int = 1,
    ) -> None:
        self.details = ClientErrorDetails(
            type=type,
            title=title,
            message=message,
            hint=hint,
            exit_code=exit_code,
        )
        super().__init__(message)


ExceptionClassifier = Callable[[BaseException, str], ClientErrorDetails | None]
ConnectionHintResolver = Callable[[BaseException], str]


@dataclass(frozen=True, slots=True)
class CliErrorPolicy:
    auth_hint: str
    connection_hint: ConnectionHintResolver
    timeout_hint: str
    debug_hint: str
    classifiers: tuple[ExceptionClassifier, ...] = ()


def debug_errors_enabled(args: list[str] | None = None) -> bool:
    if _truthy(os.getenv(f"{ENV_PREFIX}_DEBUG", "")):
        return True
    return _root_flag_enabled(args, "--debug")


def json_errors_enabled(args: list[str] | None = None) -> bool:
    return _root_flag_enabled(args, "--json")


def normalize_exception(
    exc: BaseException,
    *,
    policy: CliErrorPolicy | None = None,
) -> ClientErrorDetails:
    if isinstance(exc, ClientError):
        return exc.details

    selected_policy = policy or CLIENT_ERROR_POLICY
    unloaded = next((item for item in exception_chain(exc) if isinstance(item, ProgramError)), None)
    if unloaded is not None:
        return ClientErrorDetails(
            type="invalid_handler",
            title="Program not loaded",
            message=str(unloaded),
            hint=unloaded.hint,
            exit_code=2,
        )

    messages = [_message_from_exception(item) for item in exception_chain(exc)]
    combined = " ".join(item.lower() for item in messages if item)
    message = _first_message(messages) or _class_title(exc)

    task_error = _task_error_details(exc, message)
    if task_error is not None:
        return task_error

    if any(isinstance(item, ImageBuildError) for item in exception_chain(exc)):
        return ClientErrorDetails(
            type="image_build_failed",
            title="Image build failed",
            message=message,
            hint="Fix the failing build step shown above, then run the command again.",
        )

    refused = next(
        (item for item in exception_chain(exc) if isinstance(item, DeploymentRefusedError)), None
    )
    if refused is not None:
        return ClientErrorDetails(
            type="deploy_refused",
            title="Deploy refused",
            message=str(refused),
            hint="Nothing was deployed. Make each change above, then deploy again.",
            refusals=tuple(refused.refusals),
        )

    if _is_forbidden_error(exc):
        return ClientErrorDetails(
            type="permission_denied",
            title="Access denied",
            message=message,
            hint="Check the selected workspace or ask an administrator for access.",
        )

    if _is_auth_error(exc):
        return ClientErrorDetails(
            type="authentication_failed",
            title="Authentication failed",
            message=_clean_auth_message(message),
            hint=selected_policy.auth_hint,
        )

    if any(isinstance(item, LocalFileChangedError) for item in exception_chain(exc)):
        return ClientErrorDetails(
            type="local_file_changed",
            title="Local file changed",
            message=message,
            hint=(
                "The file changed during the upload. "
                "Run the command again once nothing is writing to it."
            ),
        )

    if any(isinstance(item, StorageTransferError) for item in exception_chain(exc)):
        return ClientErrorDetails(
            type="storage_transfer_failed",
            title="Storage transfer failed",
            message=message,
            hint="The connection to object storage dropped. Run the command again.",
        )

    if _is_timeout_error(exc, combined):
        return ClientErrorDetails(
            type="request_timed_out",
            title="Request timed out",
            message=message,
            hint=selected_policy.timeout_hint,
        )

    if _is_connection_error(exc, combined):
        return ClientErrorDetails(
            type="control_plane_unavailable",
            title="Control plane unavailable",
            message=message,
            hint=selected_policy.connection_hint(exc),
        )

    coded = _details_from_error_code(exc, message)
    if coded is not None:
        return coded

    for classifier in selected_policy.classifiers:
        details = classifier(exc, message)
        if details is not None:
            return details

    return ClientErrorDetails(
        type="unexpected_error",
        title="Unexpected error",
        message=message,
        hint=selected_policy.debug_hint,
    )


_CODE_TITLES: dict[str, str] = {
    "not_found": "Not found",
    "conflict": "Conflict",
    "expired_cursor": "Cursor expired",
    "invalid_input": "Invalid input",
    "upstream_unavailable": "Upstream unavailable",
}


def _details_from_error_code(
    exc: BaseException,
    message: str,
) -> ClientErrorDetails | None:
    for item in exception_chain(exc):
        code = (
            item.code.value
            if isinstance(item, ApiError) and item.code is not None
            else item.code
            if isinstance(item, HttpApiError)
            else ""
        )
        if not code:
            continue
        return ClientErrorDetails(
            type=code,
            title=_CODE_TITLES.get(code, label(code)),
            message=message,
        )
    return None


def render_exception(
    exc: BaseException,
    *,
    json_output: bool,
    console: Console = error_console,
    policy: CliErrorPolicy | None = None,
) -> int:
    details = normalize_exception(exc, policy=policy)
    if json_output:
        print_json_line(details.model_dump(), file=console.file)
    else:
        render_error(details, console=console)
    return details.exit_code


def render_error(details: ClientErrorDetails, *, console: Console = error_console) -> None:
    body = Text()
    body.append(mask_secrets(details.message), style=theme.EMPHASIS)
    if details.hint:
        body.append("\n")
        body.append("Next step  ", style=theme.MUTED)
        body.append(mask_secrets(details.hint))
    console.print(card(details.title, body, tone="error"))


def mask_secrets(value: str) -> str:
    masked = _TOKEN_PATTERN.sub(_mask_token_match, value)
    return _BEARER_PATTERN.sub(
        lambda match: f"{match.group(1)}{_mask_token(match.group(2))}",
        masked,
    )


def _message_from_exception(exc: BaseException) -> str:
    if isinstance(exc, HttpApiError) or (isinstance(exc, ApiError) and exc.code is None):
        return _response_message(exc)
    if isinstance(exc, urllib.error.HTTPError):
        return f"HTTP {exc.code}: {exc.reason}"
    raw = str(exc).strip()
    if not raw:
        return ""
    message = _message_from_payload(raw)
    if _is_html_body(message):
        return ""
    return _bounded_message(mask_secrets(message))


def _response_message(exc: HttpApiError | ApiError) -> str:
    body = (exc.message if isinstance(exc, ApiError) else str(exc)).strip()
    if body:
        extracted = _extracted_json_message(body)
        if extracted:
            return mask_secrets(extracted)
        if not _is_unreadable_body(body):
            return mask_secrets(str(exc) if isinstance(exc, ApiError) else body)
    origin = _request_origin(exc)
    if origin:
        return f"HTTP {exc.status_code} from {origin}"
    return f"HTTP {exc.status_code}"


def _is_unreadable_body(body: str) -> bool:
    return _is_html_body(body) or len(body.lstrip()) > _MAX_BODY_MESSAGE_CHARS


def _is_html_body(body: str) -> bool:
    return body.lstrip().startswith("<")


def _bounded_message(message: str) -> str:
    if len(message) <= _MAX_BODY_MESSAGE_CHARS:
        return message
    remaining = _MAX_BODY_MESSAGE_CHARS - len(_TRUNCATED_MESSAGE_MARKER)
    head_size = (remaining * 3) // 5
    tail_size = remaining - head_size
    return message[:head_size].rstrip() + _TRUNCATED_MESSAGE_MARKER + message[-tail_size:].lstrip()


def _request_origin(exc: BaseException) -> str:
    for item in exception_chain(exc):
        if isinstance(item, urllib.error.HTTPError | ApiError):
            parts = urllib.parse.urlsplit(item.url or "")
            if parts.scheme and parts.netloc:
                return f"{parts.scheme}://{parts.netloc}"
    return ""


def _message_from_payload(raw: str) -> str:
    text = raw.strip()
    return _extracted_json_message(text) or text


def _extracted_json_message(text: str) -> str:
    if not text.startswith(("{", "[")):
        return ""
    try:
        payload = parse_json_value(text)
    except ValueError:
        return ""
    return _payload_message(payload)


def _payload_message(payload: JsonValue) -> str:
    if isinstance(payload, dict):
        for key in ("detail", "message", "error", "err_msg", "error_msg"):
            value = payload.get(key)
            if value:
                return _payload_message(value)
        return json.dumps(payload, sort_keys=True)
    if isinstance(payload, list):
        parts = [_payload_message(item) for item in payload]
        return "; ".join(part for part in parts if part)
    return str(payload)


def exception_chain(exc: BaseException) -> tuple[BaseException, ...]:
    chain: list[BaseException] = []
    current: BaseException | None = exc
    while current is not None and current not in chain:
        chain.append(current)
        current = current.__cause__ or current.__context__
    return tuple(chain)


def _first_message(messages: list[str]) -> str:
    for message in messages:
        if message:
            return message
    return ""


def _class_title(exc: BaseException) -> str:
    return type(exc).__name__


def _truthy(value: str) -> bool:
    return value.lower() in {"1", "true", "yes", "on"}


def _root_flag_enabled(args: list[str] | None, flag: str) -> bool:
    if not args:
        return False
    for arg in args:
        if arg == "--":
            return False
        if arg == flag:
            return True
    return False


def _is_auth_error(exc: BaseException) -> bool:
    for item in exception_chain(exc):
        if isinstance(item, PermissionError):
            return True
        if isinstance(item, HttpApiError | ApiError) and item.status_code == 401:
            return True
        if isinstance(item, urllib.error.HTTPError) and item.code == 401:
            return True
    return False


def _is_forbidden_error(exc: BaseException) -> bool:
    return any(
        (isinstance(item, HttpApiError | ApiError) and item.status_code == 403)
        or (isinstance(item, urllib.error.HTTPError) and item.code == 403)
        for item in exception_chain(exc)
    )


def _is_connection_error(exc: BaseException, message: str) -> bool:
    return isinstance(exc, ConnectionError | urllib.error.URLError | ApiConnectionError) or any(
        item in message for item in ("connection refused", "name or service not known")
    )


def _is_timeout_error(exc: BaseException, message: str) -> bool:
    return isinstance(exc, TimeoutError) or "timed out" in message


def _task_error_details(
    exc: BaseException,
    message: str,
) -> ClientErrorDetails | None:
    for item in exception_chain(exc):
        if isinstance(item, TaskCancelledError):
            return ClientErrorDetails(
                type="task_cancelled",
                title="Task cancelled",
                message="The task was cancelled before it completed.",
                exit_code=130,
            )
        if isinstance(item, RemoteTaskError):
            timed_out = item.kind == "timeout"
            return ClientErrorDetails(
                type="task_timeout" if timed_out else "task_failed",
                title="Task timed out" if timed_out else "Task failed",
                message="\n\n".join([str(item), *getattr(item, "__notes__", ())]),
                hint=""
                if item.traceback
                else f"`{CLIENT_CLI_NAME} task logs {item.task_id}` shows what it printed.",
            )
    return None


def _client_operation_classifier(
    exc: BaseException,
    message: str,
) -> ClientErrorDetails | None:
    if isinstance(exc, typer.Abort | KeyboardInterrupt):
        return ClientErrorDetails(
            type="cancelled",
            title="Cancelled",
            message="The command was cancelled.",
            exit_code=130,
        )
    if isinstance(exc, click.ClickException):
        return ClientErrorDetails(
            type="invalid_usage",
            title="Invalid command",
            message=exc.format_message(),
            hint="Run the command with --help to see the available arguments.",
            exit_code=exc.exit_code,
        )
    if isinstance(exc, InvalidInputError):
        return ClientErrorDetails(
            type="invalid_input",
            title="Invalid input",
            message=message,
            hint="Check the function's argument names and types.",
        )
    if isinstance(exc, UnsupportedFeatureError):
        return ClientErrorDetails(
            type="unsupported",
            title="Not supported yet",
            message=message,
            hint="Remove these options to deploy or run on the current platform.",
        )
    if isinstance(exc, DeploymentNotFoundError):
        return ClientErrorDetails(
            type="not_found",
            title="Not found",
            message=message,
            hint="Run `lazycloud deployment list` to see the deployments in this workspace.",
        )
    if isinstance(exc, TaskNotFoundError | WorkspaceNotFoundError):
        return ClientErrorDetails(type="not_found", title="Not found", message=message)
    if isinstance(exc, AmbiguousDeploymentError):
        return ClientErrorDetails(
            type="ambiguous_deployment",
            title="Deployment name is ambiguous",
            message=message,
            hint="Pass --app, or the deployment id from `lazycloud deployment list --json`.",
        )
    if isinstance(exc, DeploymentOperationError):
        return ClientErrorDetails(
            type="deployment_failed",
            title="Deployment failed",
            message=message,
        )
    if isinstance(exc, FunctionNotDeployedError):
        return ClientErrorDetails(
            type="not_deployed",
            title="Function not deployed",
            message=message,
            hint="Run `lazycloud deploy` for its app first.",
        )
    if isinstance(exc, ConfigurationError):
        return ClientErrorDetails(
            type="configuration_error",
            title="Configuration needed",
            message=message,
        )
    if isinstance(exc, FunctionOperationError):
        return ClientErrorDetails(
            type="function_failed",
            title="Function failed",
            message=message,
        )
    if isinstance(exc, ValueError):
        return ClientErrorDetails(
            type="operation_failed",
            title="Invalid command input",
            message=message,
        )
    if isinstance(exc, SdkError):
        return ClientErrorDetails(type="command_failed", title="Command failed", message=message)
    return None


def _clean_auth_message(message: str) -> str:
    lower = message.lower()
    if "invalid token" in lower:
        return "invalid token"
    if "403" in lower or "forbidden" in lower:
        return "forbidden"
    if "401" in lower or "unauthorized" in lower:
        return "unauthorized"
    return message or "authentication failed"


def _mask_token_match(match: re.Match[str]) -> str:
    return _mask_token(match.group(0))


def _mask_token(value: str) -> str:
    if len(value) <= 8:
        return "***"
    return f"{value[:4]}...{value[-4:]}"


def _client_connection_hint(exc: BaseException) -> str:
    del exc
    return (
        "Check that the control plane is running and that the active profile endpoint is correct."
    )


CLIENT_ERROR_POLICY = CliErrorPolicy(
    auth_hint=f"Run `{CLIENT_CLI_NAME} login` to sign in again.",
    connection_hint=_client_connection_hint,
    timeout_hint="Retry the command or check service logs if the operation keeps timing out.",
    debug_hint="Run the command again with `--debug` to see the full traceback.",
    classifiers=(_client_operation_classifier,),
)


__all__ = [
    "CliErrorPolicy",
    "ClientError",
    "ClientErrorDetails",
    "debug_errors_enabled",
    "exception_chain",
    "json_errors_enabled",
    "mask_secrets",
    "normalize_exception",
    "render_exception",
]
