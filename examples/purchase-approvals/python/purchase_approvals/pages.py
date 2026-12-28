"""The HTML the app sends: the requests page and the page for a refused action."""

from datetime import datetime
from html import escape
from pathlib import Path

from purchase_approvals.models import PurchaseRequest, Status, Verdict, format_cents

FONTS = (
    "https://fonts.googleapis.com/css2"
    "?family=Instrument+Sans:wght@400..600&family=JetBrains+Mono:wght@400..500&display=swap"
)

ASSETS = Path(__file__).parents[1] / "assets"
STYLE = (ASSETS / "style.css").read_text(encoding="utf-8")
REMEMBER_NAME = (ASSETS / "remember-name.js").read_text(encoding="utf-8")


def render_page(requests: list[PurchaseRequest]) -> str:
    pending = sum(request.status is Status.PENDING for request in requests)
    if requests:
        listing = (
            "<table><thead><tr><th>Item</th><th class=amount>Amount</th><th>Requested by</th>"
            "<th>Status</th><th><span hidden>Decide</span></th></tr></thead>"
            f"<tbody>{''.join(_row(request) for request in requests)}</tbody></table>"
        )
    else:
        listing = (
            "<p class=empty>No requests yet"
            "<span>Fill in New request above to ask for the first purchase.</span></p>"
        )
    return _document(
        "<header><h1>Purchase requests</h1>"
        "<label class=who>Your name"
        '<input id=name maxlength=60 required autocomplete=name placeholder="Dana Reyes">'
        "</label></header>"
        "<section class=panel><div class=panel-head><h2>New request</h2></div>"
        '<form class=new method=post action="/requests"><input type=hidden name=name>'
        '<label>Item<input name=item maxlength=120 required placeholder="Standing desk"></label>'
        "<label>Amount in dollars"
        '<input name=amount inputmode=decimal required placeholder="449.00"></label>'
        "<label>Reason"
        '<input name=reason maxlength=500 required placeholder="Replaces a broken one"></label>'
        "<button class=primary>Submit request</button></form></section>"
        "<section class=panel><div class=panel-head><h2>Requests</h2>"
        f"<span>{pending} pending</span></div>{listing}</section>"
        f"<script>{REMEMBER_NAME}</script>"
    )


def render_refusal(message: str) -> str:
    return _document(
        "<header><h1>Purchase requests</h1></header>"
        "<section class=panel><div class=panel-head><h2>That did not go through</h2></div>"
        f"<div class=notice><p>{escape(message[:1].upper() + message[1:])}</p>"
        '<a href="/">Back to the requests</a></div></section>'
    )


def _row(request: PurchaseRequest) -> str:
    decided = ""
    if request.decided_by is not None and request.decided_at is not None:
        decided = f"<small>by {escape(request.decided_by)} {_time(request.decided_at)}</small>"
    return (
        f"<tr><td class=item>{escape(request.item)}<small>{escape(request.reason)}</small></td>"
        f"<td class=amount>{format_cents(request.amount_cents)}</td>"
        f"<td>{escape(request.requested_by)}<small>{_time(request.submitted_at)}</small></td>"
        f'<td><span class="status {request.status}">{request.status.capitalize()}</span>'
        f"{decided}</td><td class=actions>{_decision_buttons(request)}</td></tr>"
    )


def _time(at: datetime) -> str:
    return f'<time datetime="{at.isoformat()}">{at:%b} {at.day}, {at:%H:%M} UTC</time>'


def _decision_buttons(request: PurchaseRequest) -> str:
    if request.status is not Status.PENDING:
        return ""
    return (
        "<form method=post><input type=hidden name=name>"
        f'<button class=primary formaction="/requests/{request.id}/{Verdict.APPROVE}">'
        "Approve</button>"
        f'<button formaction="/requests/{request.id}/{Verdict.REJECT}">Reject</button></form>'
    )


def _document(body: str) -> str:
    return (
        '<!doctype html><html lang="en"><head><meta charset="utf-8">'
        '<meta name="viewport" content="width=device-width, initial-scale=1">'
        f'<title>Purchase requests</title><link rel="stylesheet" href="{FONTS}">'
        f"<style>{STYLE}</style></head><body><main>{body}</main></body></html>"
    )
