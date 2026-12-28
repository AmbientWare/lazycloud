"""Read balance transactions from the Stripe API."""

from datetime import datetime

import httpx
from pydantic import BaseModel, ValidationError

from revenue_dashboard.models import Transaction
from revenue_dashboard.sync import PaymentsError

STRIPE_URL = "https://api.stripe.com/v1/balance_transactions"
PAGE_SIZE = 100
MAX_PAGES = 500


class TransactionPage(BaseModel):
    data: list[Transaction]
    has_more: bool


def list_transactions(api_key: str, since: datetime) -> list[Transaction]:
    found: list[Transaction] = []
    params: dict[str, str | int] = {"limit": PAGE_SIZE, "created[gte]": int(since.timestamp())}
    with httpx.Client(auth=(api_key, ""), timeout=30) as client:
        for _ in range(MAX_PAGES):
            page = _get_page(client, params)
            found.extend(page.data)
            if not page.has_more or not page.data:
                return found
            params["starting_after"] = page.data[-1].id
    raise PaymentsError(
        f"more than {MAX_PAGES * PAGE_SIZE} transactions since {since:%Y-%m-%d}; "
        "this example reads them one page at a time and stops there"
    )


def _get_page(client: httpx.Client, params: dict[str, str | int]) -> TransactionPage:
    try:
        response = client.get(STRIPE_URL, params=params)
    except httpx.HTTPError as error:
        raise PaymentsError(f"could not reach Stripe: {type(error).__name__}") from error
    if response.status_code == httpx.codes.UNAUTHORIZED:
        raise PaymentsError("Stripe rejected the API key")
    if response.is_error:
        raise PaymentsError(f"Stripe answered {response.status_code}")
    try:
        return TransactionPage.model_validate_json(response.content)
    except ValidationError as error:
        raise PaymentsError("Stripe sent a response this example cannot read") from error
