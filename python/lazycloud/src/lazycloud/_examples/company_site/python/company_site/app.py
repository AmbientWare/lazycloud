"""A public company website with a waitlist that emails each signup a confirmation.

Store the secrets with `uv run python -m company_site.configure`, then deploy
with `uv run lazycloud deploy company_site.app:app`.
"""

import os
from datetime import UTC, datetime

from lazycloud import App, Image, Map, Secret

from company_site.waitlist import Signup, load_signups
from company_site.web import create_site

app = App("company_site")

RESEND_API_KEY = Secret("RESEND_API_KEY")
WAITLIST_SENDER = Secret("WAITLIST_SENDER")

SIGNUPS = Map("company-site-signups")

image = Image.from_uv(".")
email_image = Image.from_uv(".", groups=["email"])


@app.function(
    name="send-confirmation",
    image=email_image,
    cpu=0.25,
    memory="256Mi",
    timeout_seconds=60,
    retries=4,
    retry_delay_seconds=30,
    max_pending_tasks=200,
    secrets=[RESEND_API_KEY.name, WAITLIST_SENDER.name],
)
def send_confirmation(signup_id: str) -> Signup | None:
    from company_site.resend import send_confirmation_email

    stored = SIGNUPS.get(signup_id)
    if stored is None:
        return None
    signup = Signup.model_validate(stored)
    if signup.confirmation_sent_at is not None:
        return signup
    send_confirmation_email(
        os.environ[RESEND_API_KEY.name], os.environ[WAITLIST_SENDER.name], signup
    )
    signup = signup.model_copy(update={"confirmation_sent_at": datetime.now(UTC)})
    SIGNUPS.set(signup.id, signup.model_dump(mode="json"), ttl=0)
    return signup


@app.function(
    name="list-signups",
    image=image,
    cpu=0.25,
    memory="256Mi",
    timeout_seconds=300,
    retries=1,
)
def list_signups() -> list[Signup]:
    return load_signups(SIGNUPS)


def queue_confirmation(signup_id: str) -> None:
    send_confirmation.spawn(signup_id)


api = create_site(SIGNUPS, queue_confirmation)
site = app.asgi(
    name="site",
    image=image,
    cpu=0.25,
    memory="256Mi",
    concurrent_requests=16,
    keep_warm_seconds=300,
    # Visitors have no LazyCloud token, so the pages and the form are public.
    authorized=False,
)(api)
