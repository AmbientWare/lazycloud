"""The HTML the app sends: the requests page and the page for a refused action."""

from datetime import datetime
from html import escape

from purchase_approvals.models import PurchaseRequest, Status, Verdict, format_cents

FONTS = (
    "https://fonts.googleapis.com/css2"
    "?family=Instrument+Sans:wght@400..600&family=JetBrains+Mono:wght@400..500&display=swap"
)

STYLE = """
:root {
  color-scheme: dark;
  --background: #101010; --card: #181818; --muted: #232323; --border: #333333;
  --foreground: #f2f2f2; --muted-foreground: #a3a3a3; --brand: #76d6f5;
  --positive: #7fd0a4; --warning: hsl(43 90% 60%); --destructive: oklch(0.704 0.191 22.216);
  --sans: "Instrument Sans", ui-sans-serif, system-ui, sans-serif;
  --mono: "JetBrains Mono", ui-monospace, monospace;
}
* { box-sizing: border-box; }
body {
  margin: 0; padding: 16px; background: var(--background); color: var(--foreground);
  font: 14px/1.45 var(--sans); font-variant-numeric: tabular-nums;
  -webkit-font-smoothing: antialiased;
}
main { max-width: 1120px; margin: 0 auto; display: grid; gap: 12px; }
header { display: flex; flex-wrap: wrap; align-items: end; justify-content: space-between; }
header { gap: 12px; padding: 8px 0; }
h1 { margin: 0; font-size: 20px; line-height: 28px; font-weight: 600; }
h2 { margin: 0; font-size: 14px; font-weight: 500; }
a { color: inherit; }
label { display: grid; gap: 4px; font-size: 12px; color: var(--muted-foreground); }
input, button { height: 32px; border: 1px solid var(--border); border-radius: 0; }
input, button { font: inherit; color: var(--foreground); }
input { width: 100%; padding: 0 8px; background: var(--muted); }
input::placeholder { color: #707070; }
input:focus-visible { outline: 0; border-color: var(--brand); }
button { padding: 0 12px; background: transparent; font-weight: 500; cursor: pointer; }
button { white-space: nowrap; transition: background-color 150ms, border-color 150ms; }
button:hover { background: var(--muted); border-color: #5b5b5b; }
button.primary { background: var(--brand); border-color: var(--brand); }
button.primary { color: var(--background); }
button.primary:hover { background: #a1e6fb; border-color: #a1e6fb; }
button:focus-visible, a:focus-visible { outline: 2px solid var(--brand); outline-offset: 2px; }
.panel { background: var(--card); border: 1px solid var(--border); min-width: 0; }
.panel-head { display: flex; justify-content: space-between; align-items: baseline; }
.panel-head { padding: 8px 12px; border-bottom: 1px solid var(--border); }
.panel-head span, small, th, .empty span { color: var(--muted-foreground); }
.panel-head span { font-size: 12px; }
.who { width: 240px; }
.new { display: grid; grid-template-columns: 2fr 1fr 3fr auto; gap: 12px; align-items: end; }
.new, .notice { padding: 12px; }
.notice p { margin: 0 0 12px; }
td.amount, small time, input[name=amount] { font-family: var(--mono); }
table { width: 100%; border-collapse: collapse; }
th, td { padding: 12px; text-align: left; vertical-align: top; }
th { padding-block: 8px; font-size: 11px; line-height: 16px; font-weight: 400; }
tbody tr + tr { border-top: 1px solid var(--border); }
thead { border-bottom: 1px solid var(--border); }
small { display: block; font-size: 12px; }
small time { font-size: 11px; }
.amount { text-align: right; white-space: nowrap; }
.status { display: flex; align-items: center; gap: 8px; }
.status::before { content: ""; width: 8px; height: 8px; border-radius: 50%; }
.status::before { background: currentColor; }
.pending { color: var(--warning); }
.approved { color: var(--positive); }
.rejected { color: var(--destructive); }
.actions form { display: flex; gap: 8px; justify-content: end; }
.actions button { height: 28px; font-size: 12px; }
.empty { padding: 48px 12px; text-align: center; }
.empty span { display: block; font-size: 12px; }
@media (max-width: 720px) {
  body { padding: 12px; }
  .who { width: 100%; }
  .new { grid-template-columns: 1fr; }
  thead { position: absolute; clip-path: inset(50%); }
  tbody, td { display: block; }
  tr { display: grid; grid-template-columns: 1fr auto; gap: 8px 12px; padding: 12px; }
  td { padding: 0; }
  small time { display: block; }
  .actions { grid-column: 1 / -1; }
  .actions:empty { display: none; }
  .actions form { justify-content: stretch; }
  .actions button { flex: 1; height: 32px; }
}
@media (prefers-reduced-motion: reduce) { button { transition: none; } }
"""

REMEMBER_NAME = """
const who = document.getElementById("name");
who.value = localStorage.getItem("name") || "";
who.addEventListener("input", () => localStorage.setItem("name", who.value));
document.addEventListener("submit", (event) => {
  if (who.reportValidity()) event.target.elements.namedItem("name").value = who.value;
  else event.preventDefault();
});
"""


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
