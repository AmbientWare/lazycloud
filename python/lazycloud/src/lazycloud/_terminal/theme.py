from __future__ import annotations

from enum import Enum

from rich.style import Style
from rich.text import Text

from lazycloud.contracts.api import DeploymentPlanAction

SUCCESS = Style(color="green")
ERROR = Style(color="red")
WARNING = Style(color="yellow")
PENDING = Style(color="magenta")
RUNNING = Style(color="cyan")
INFO = Style(color="blue")
MUTED = Style(dim=True)
EMPHASIS = Style(bold=True)
PLAIN = Style()
BORDER = Style(color="bright_black")
TABLE_HEADER = Style(color="cyan", bold=True)
ROW_ALT = Style(dim=True)

_STATE_STYLES: dict[str, Style] = {
    "active": SUCCESS,
    "approved": SUCCESS,
    "complete": SUCCESS,
    "healthy": SUCCESS,
    "ready": SUCCESS,
    "reused": SUCCESS,
    "action_required": ERROR,
    "denied": ERROR,
    "error": ERROR,
    "failed": ERROR,
    "timeout": ERROR,
    "cancelled": WARNING,
    "cordoned": WARNING,
    "degraded": WARNING,
    "disconnect_draining": WARNING,
    "draining": WARNING,
    "expired": WARNING,
    "retiring": WARNING,
    "retiring_authorization": WARNING,
    "revoking": WARNING,
    "stopped": WARNING,
    "awaiting_authorization": PENDING,
    "created": PENDING,
    "pending": PENDING,
    "reconnect_pending": PENDING,
    "retry": PENDING,
    "submitted": PENDING,
    "planning": RUNNING,
    "running": RUNNING,
    "validating": RUNNING,
    "verifying": RUNNING,
    "verifying_revocation": RUNNING,
    "deleted": MUTED,
    "exited": MUTED,
    "released": MUTED,
    "retired": MUTED,
    "revoked": MUTED,
}


def state_style(state: object) -> Style:
    raw = state.value if isinstance(state, Enum) else state
    return _STATE_STYLES.get(str(raw).strip().lower().replace("-", "_"), PLAIN)


def deployment_action_style(action: DeploymentPlanAction) -> Style:
    return {
        DeploymentPlanAction.add: SUCCESS,
        DeploymentPlanAction.remove: ERROR,
        DeploymentPlanAction.redeploy: WARNING,
        DeploymentPlanAction.retain: PLAIN,
    }[action]


def styled(message: str, style: Style = PLAIN) -> Text:
    return Text(message, style=style)


__all__ = [
    "BORDER",
    "EMPHASIS",
    "ERROR",
    "INFO",
    "MUTED",
    "PENDING",
    "PLAIN",
    "ROW_ALT",
    "RUNNING",
    "SUCCESS",
    "TABLE_HEADER",
    "WARNING",
    "deployment_action_style",
    "state_style",
    "styled",
]
