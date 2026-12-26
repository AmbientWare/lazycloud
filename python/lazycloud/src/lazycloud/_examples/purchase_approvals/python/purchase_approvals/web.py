"""The requests page and the JSON routes."""

from collections.abc import Callable
from datetime import UTC, datetime
from typing import Annotated
from urllib.parse import parse_qs

from fastapi import Depends, FastAPI, Request, status
from fastapi.responses import HTMLResponse, JSONResponse, RedirectResponse, Response
from lazycloud.exceptions import SdkError
from pydantic import ValidationError

from purchase_approvals.ledger import Ledger, LedgerFull
from purchase_approvals.models import (
    AlreadyDecided,
    Decision,
    InvalidSubmission,
    PurchaseRequest,
    Refusal,
    Submission,
    UnknownRequest,
    Verdict,
    parse_dollars,
)
from purchase_approvals.pages import render_page, render_refusal


class NoticeNotQueued(Refusal):
    pass


REFUSAL_STATUS: dict[type[Refusal], int] = {
    InvalidSubmission: 422,
    UnknownRequest: status.HTTP_404_NOT_FOUND,
    AlreadyDecided: status.HTTP_409_CONFLICT,
    LedgerFull: status.HTTP_409_CONFLICT,
    NoticeNotQueued: status.HTTP_502_BAD_GATEWAY,
}


async def form_fields(request: Request) -> dict[str, str]:
    body = (await request.body()).decode("utf-8", "replace")
    return {name: values[-1] for name, values in parse_qs(body).items()}


def submission_from_form(fields: dict[str, str]) -> Submission:
    try:
        return Submission(
            item=fields.get("item", ""),
            amount_cents=parse_dollars(fields.get("amount", "")),
            reason=fields.get("reason", ""),
            requested_by=fields.get("name", ""),
        )
    except ValidationError as error:
        raise _invalid(error) from None


def decision_from_form(fields: dict[str, str]) -> Decision:
    try:
        return Decision(decided_by=fields.get("name", ""))
    except ValidationError as error:
        raise _invalid(error) from None


def _invalid(error: ValidationError) -> InvalidSubmission:
    first = error.errors()[0]
    return InvalidSubmission(f"{first['loc'][0]}: {first['msg']}")


def create_api(ledger: Ledger, notify: Callable[[PurchaseRequest], object]) -> FastAPI:
    api = FastAPI(title="Purchase approvals")

    def decide(request_id: str, verdict: Verdict, decision: Decision) -> PurchaseRequest:
        decided = ledger.decide(request_id, verdict, decision.decided_by, datetime.now(UTC))
        try:
            notify(decided)
        except SdkError as error:
            raise NoticeNotQueued(
                f"the request is {decided.status}, but its Slack message was not queued: {error}"
            ) from error
        return decided

    @api.exception_handler(Refusal)
    def refuse(request: Request, error: Refusal) -> Response:
        code = REFUSAL_STATUS[type(error)]
        if request.url.path.startswith("/api/"):
            return JSONResponse({"detail": str(error)}, status_code=code)
        return HTMLResponse(render_refusal(str(error)), status_code=code)

    @api.get("/", response_class=HTMLResponse)
    def page() -> str:
        return render_page(ledger.newest_first())

    @api.post("/requests")
    def submit_form(fields: Annotated[dict[str, str], Depends(form_fields)]) -> RedirectResponse:
        ledger.submit(submission_from_form(fields), datetime.now(UTC))
        return RedirectResponse("/", status.HTTP_303_SEE_OTHER)

    @api.post("/requests/{request_id}/{verdict}")
    def decide_form(
        request_id: str,
        verdict: Verdict,
        fields: Annotated[dict[str, str], Depends(form_fields)],
    ) -> RedirectResponse:
        decide(request_id, verdict, decision_from_form(fields))
        return RedirectResponse("/", status.HTTP_303_SEE_OTHER)

    @api.get("/api/requests")
    def list_requests() -> list[PurchaseRequest]:
        return ledger.newest_first()

    @api.post("/api/requests", status_code=status.HTTP_201_CREATED)
    def submit(submission: Submission) -> PurchaseRequest:
        return ledger.submit(submission, datetime.now(UTC))

    @api.post("/api/requests/{request_id}/{verdict}")
    def decide_request(request_id: str, verdict: Verdict, decision: Decision) -> PurchaseRequest:
        return decide(request_id, verdict, decision)

    return api
