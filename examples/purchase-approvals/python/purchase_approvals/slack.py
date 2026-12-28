"""Post each decision to a Slack incoming webhook."""

import httpx

from purchase_approvals.models import PurchaseRequest, format_cents


class SlackError(RuntimeError):
    pass


def decision_message(request: PurchaseRequest) -> dict[str, str]:
    return {
        "text": (
            f"*{request.status.capitalize()}:* {_escape(request.item)} "
            f"for {format_cents(request.amount_cents)}\n"
            f"Requested by {_escape(request.requested_by)}: {_escape(request.reason)}\n"
            f"Decided by {_escape(request.decided_by or 'nobody')}"
        )
    }


def post_decision(webhook_url: str, request: PurchaseRequest) -> None:
    try:
        response = httpx.post(webhook_url, json=decision_message(request), timeout=10)
    except httpx.HTTPError as exc:
        # The webhook URL is the credential, and httpx errors quote it.
        raise SlackError(f"could not reach Slack: {type(exc).__name__}") from None
    if not response.is_success:
        raise SlackError(f"Slack answered {response.status_code}")


def _escape(text: str) -> str:
    # People type the item, the reason and their name, so none may become a mention or a link.
    return text.replace("&", "&amp;").replace("<", "&lt;").replace(">", "&gt;")
