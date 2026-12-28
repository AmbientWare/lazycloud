"""Send the waitlist confirmation email through Resend's HTTP API."""

import httpx
from pydantic import BaseModel, Field

from company_site.waitlist import Signup

RESEND_EMAILS_URL = "https://api.resend.com/emails"
COMPANY = "Fernhill"


class ResendError(RuntimeError):
    pass


class OutgoingEmail(BaseModel):
    sender: str = Field(serialization_alias="from")
    to: list[str]
    subject: str
    text: str
    html: str


def confirmation_email(sender: str, signup: Signup) -> OutgoingEmail:
    line = (
        f"Thanks for joining the {COMPANY} waitlist. We will write again when your invite is ready."
    )
    return OutgoingEmail(
        sender=sender,
        to=[signup.email],
        subject=f"You are on the {COMPANY} waitlist",
        text=f"{line}\n\nIf you did not sign up, ignore this email.",
        html=f"<p>{line}</p><p>If you did not sign up, ignore this email.</p>",
    )


def send_confirmation_email(api_key: str, sender: str, signup: Signup) -> None:
    try:
        response = httpx.post(
            RESEND_EMAILS_URL,
            headers={
                "Authorization": f"Bearer {api_key}",
                # Resend sends one email per key for 24 hours, so a retry cannot send a second.
                "Idempotency-Key": f"waitlist-confirmation/{signup.id}",
            },
            json=confirmation_email(sender, signup).model_dump(by_alias=True),
            timeout=15,
        )
    except httpx.HTTPError as exc:
        raise ResendError(f"could not reach Resend: {type(exc).__name__}") from exc
    if not response.is_success:
        raise ResendError(f"Resend answered {response.status_code}: {response.text[:300]}")
