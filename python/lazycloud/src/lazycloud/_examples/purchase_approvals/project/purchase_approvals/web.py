"""The requests page and the JSON routes, all behind the team and approver keys."""

from collections.abc import Callable
from datetime import UTC, datetime
from typing import Annotated
from urllib.parse import parse_qs

from fastapi import Depends, FastAPI, Header, HTTPException, Request, status
from fastapi.responses import HTMLResponse, JSONResponse, RedirectResponse, Response
from lazycloud.exceptions import SdkError
from pydantic import ValidationError

from purchase_approvals.access import AccessKeys, Person, identify
from purchase_approvals.ledger import Ledger, LedgerFull
from purchase_approvals.models import (
    AlreadyDecided,
    InvalidSubmission,
    NotAllowed,
    PurchaseRequest,
    Refusal,
    Submission,
    UnknownRequest,
    Verdict,
    parse_dollars,
)
from purchase_approvals.pages import render_page, render_refusal

SIGN_IN_PROMPT = 'Basic realm="Purchase approvals: your name and the team key", charset="UTF-8"'


class NoticeNotQueued(Refusal):
    pass


REFUSAL_STATUS: dict[type[Refusal], int] = {
    InvalidSubmission: 422,
    UnknownRequest: status.HTTP_404_NOT_FOUND,
    NotAllowed: status.HTTP_403_FORBIDDEN,
    AlreadyDecided: status.HTTP_409_CONFLICT,
    LedgerFull: status.HTTP_409_CONFLICT,
    NoticeNotQueued: status.HTTP_502_BAD_GATEWAY,
}


def same_site(request: Request, sec_fetch_site: Annotated[str | None, Header()] = None) -> None:
    # A browser adds the saved sign-in to every request for this site, even
    # one a form on another site sends. Sec-Fetch-Site says where it came from.
    if request.method != "GET" and sec_fetch_site not in (None, "same-origin", "none"):
        raise HTTPException(status.HTTP_403_FORBIDDEN, "this request came from another site")


async def form_fields(request: Request) -> dict[str, str]:
    body = (await request.body()).decode("utf-8", "replace")
    return {name: values[-1] for name, values in parse_qs(body).items()}


def submission_from_form(fields: dict[str, str]) -> Submission:
    try:
        return Submission(
            item=fields.get("item", ""),
            amount_cents=parse_dollars(fields.get("amount", "")),
            reason=fields.get("reason", ""),
        )
    except ValidationError as error:
        first = error.errors()[0]
        raise InvalidSubmission(f"{first['loc'][0]}: {first['msg']}") from None


def create_api(
    ledger: Ledger,
    keys: Callable[[], AccessKeys],
    notify: Callable[[PurchaseRequest], object],
) -> FastAPI:
    api = FastAPI(title="Purchase approvals", dependencies=[Depends(same_site)])

    def signed_in(authorization: Annotated[str | None, Header()] = None) -> Person:
        person = identify(authorization, keys())
        if person is None:
            raise HTTPException(
                status.HTTP_401_UNAUTHORIZED,
                "sign in with your name and the team key",
                headers={"WWW-Authenticate": SIGN_IN_PROMPT},
            )
        return person

    def decide(request_id: str, verdict: Verdict, person: Person) -> PurchaseRequest:
        decided = ledger.decide(request_id, verdict, person, datetime.now(UTC))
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
    def page(person: Annotated[Person, Depends(signed_in)]) -> str:
        return render_page(person, ledger.newest_first())

    @api.post("/requests")
    def submit_form(
        person: Annotated[Person, Depends(signed_in)],
        fields: Annotated[dict[str, str], Depends(form_fields)],
    ) -> RedirectResponse:
        ledger.submit(submission_from_form(fields), person, datetime.now(UTC))
        return RedirectResponse("/", status.HTTP_303_SEE_OTHER)

    @api.post("/requests/{request_id}/{verdict}")
    def decide_form(
        request_id: str, verdict: Verdict, person: Annotated[Person, Depends(signed_in)]
    ) -> RedirectResponse:
        decide(request_id, verdict, person)
        return RedirectResponse("/", status.HTTP_303_SEE_OTHER)

    @api.get("/api/requests")
    def list_requests(person: Annotated[Person, Depends(signed_in)]) -> list[PurchaseRequest]:
        return ledger.newest_first()

    @api.post("/api/requests", status_code=status.HTTP_201_CREATED)
    def submit(
        submission: Submission, person: Annotated[Person, Depends(signed_in)]
    ) -> PurchaseRequest:
        return ledger.submit(submission, person, datetime.now(UTC))

    @api.post("/api/requests/{request_id}/{verdict}")
    def decide_request(
        request_id: str, verdict: Verdict, person: Annotated[Person, Depends(signed_in)]
    ) -> PurchaseRequest:
        return decide(request_id, verdict, person)

    return api
