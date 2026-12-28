"""The website: the pages in `site/` and the route the waitlist form posts to."""

from collections.abc import Callable
from datetime import UTC, datetime
from pathlib import Path

from fastapi import FastAPI, HTTPException, status
from fastapi.staticfiles import StaticFiles
from lazycloud import Map
from lazycloud.exceptions import SdkError

from company_site.waitlist import MAX_SIGNUPS, Joined, JoinRequest, Signup, signup_id

SITE_DIR = Path(__file__).with_name("site")


def create_site(signups: Map, queue_confirmation: Callable[[str], object]) -> FastAPI:
    site = FastAPI(title="Company site", docs_url=None, redoc_url=None, openapi_url=None)

    @site.post("/waitlist", status_code=status.HTTP_202_ACCEPTED)
    def join_waitlist(request: JoinRequest) -> Joined:
        stored = signups.get(signup_id(request.email))
        if stored is not None:
            signup = Signup.model_validate(stored)
        elif len(signups) >= MAX_SIGNUPS:
            raise HTTPException(status.HTTP_503_SERVICE_UNAVAILABLE, "the waitlist is full")
        else:
            signup = Signup.new(request.email, now=datetime.now(UTC))
            signups.set(signup.id, signup.model_dump(mode="json"), ttl=0)
        if signup.confirmation_sent_at is None:
            try:
                queue_confirmation(signup.id)
            except SdkError as error:
                raise HTTPException(
                    status.HTTP_503_SERVICE_UNAVAILABLE, "could not queue the confirmation email"
                ) from error
        return Joined(email=signup.email)

    # Mounted last so /waitlist matches first.
    site.mount("/", StaticFiles(directory=SITE_DIR, html=True), name="pages")
    return site
