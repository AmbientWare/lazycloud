"""The HTML the app sends: the requests page and the page for a refused action."""

from html import escape

from purchase_approvals.access import Person, Role
from purchase_approvals.models import PurchaseRequest, Status, Verdict, format_cents

STYLE = """
:root { color-scheme: light dark; --line: #8884; --muted: #888; }
body { font: 15px/1.5 system-ui, sans-serif; max-width: 60rem; margin: 2rem auto; padding: 0 1rem; }
h1 { font-size: 1.4rem; margin-bottom: 0; }
p.who { color: var(--muted); margin-top: 0; }
form.submit { display: grid; grid-template-columns: 2fr 1fr 3fr auto; gap: .5rem; }
form.submit { margin: 1.5rem 0; }
input, button { font: inherit; padding: .4rem .6rem; }
input, button { border: 1px solid var(--line); border-radius: 6px; }
button { cursor: pointer; }
table { width: 100%; border-collapse: collapse; }
th, td { text-align: left; padding: .5rem; vertical-align: top; }
th, td { border-bottom: 1px solid var(--line); }
td.amount, th.amount { text-align: right; font-variant-numeric: tabular-nums; }
td small { color: var(--muted); display: block; }
.status { font-weight: 600; }
.approved { color: #1a7f37; }
.rejected { color: #cf222e; }
td form { display: flex; gap: .4rem; }
@media (max-width: 40rem) { form.submit { grid-template-columns: 1fr; } }
"""

COLUMNS = ("Item", "Amount", "Requested by", "Status", "")


def render_page(person: Person, requests: list[PurchaseRequest]) -> str:
    rows = "".join(_row(request, person) for request in requests)
    if not rows:
        rows = f'<tr><td colspan="{len(COLUMNS)}">No requests yet.</td></tr>'
    head = "".join(
        f'<th class="amount">{name}</th>' if name == "Amount" else f"<th>{name}</th>"
        for name in COLUMNS
    )
    return _document(
        f"<h1>Purchase requests</h1>"
        f'<p class="who">Signed in as {escape(person.name)}, {person.role}.</p>'
        f'<form class="submit" method="post" action="/requests">'
        f'<input name="item" placeholder="What to buy" maxlength="120" required>'
        f'<input name="amount" placeholder="Amount, such as 49.99" inputmode="decimal" required>'
        f'<input name="reason" placeholder="Why it is needed" maxlength="500" required>'
        f"<button>Submit request</button></form>"
        f"<table><thead><tr>{head}</tr></thead><tbody>{rows}</tbody></table>"
    )


def render_refusal(message: str) -> str:
    return _document(
        f"<h1>That did not go through</h1><p>{escape(message)}</p>"
        '<p><a href="/">Back to the requests</a></p>'
    )


def _row(request: PurchaseRequest, person: Person) -> str:
    status = f'<span class="status {request.status}">{request.status.capitalize()}</span>'
    if request.decided_by is not None:
        status += f"<small>by {escape(request.decided_by)}</small>"
    return (
        f"<tr><td>{escape(request.item)}<small>{escape(request.reason)}</small></td>"
        f'<td class="amount">{format_cents(request.amount_cents)}</td>'
        f"<td>{escape(request.requested_by)}"
        f"<small>{request.submitted_at:%b %d, %H:%M} UTC</small></td>"
        f"<td>{status}</td><td>{_decision_buttons(request, person)}</td></tr>"
    )


def _decision_buttons(request: PurchaseRequest, person: Person) -> str:
    if request.status is not Status.PENDING or person.role is not Role.APPROVER:
        return ""
    return (
        '<form method="post">'
        f'<button formaction="/requests/{request.id}/{Verdict.APPROVE}">Approve</button>'
        f'<button formaction="/requests/{request.id}/{Verdict.REJECT}">Reject</button>'
        "</form>"
    )


def _document(body: str) -> str:
    return (
        '<!doctype html><html lang="en"><head><meta charset="utf-8">'
        '<meta name="viewport" content="width=device-width, initial-scale=1">'
        f"<title>Purchase requests</title><style>{STYLE}</style></head>"
        f"<body>{body}</body></html>"
    )
