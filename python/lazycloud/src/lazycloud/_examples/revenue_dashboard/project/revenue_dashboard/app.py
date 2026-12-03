"""A private sales dashboard fed by Stripe.

Store the secrets with `uv run python -m revenue_dashboard.configure`, then
deploy with `uv run lazycloud deploy revenue_dashboard.app:app`.
"""

import os
from datetime import UTC, datetime
from functools import partial

from lazycloud import App, Image, Map, Secret

from revenue_dashboard.models import Ledger
from revenue_dashboard.sync import refresh_ledger
from revenue_dashboard.totals import SYNC_MINUTES
from revenue_dashboard.web import create_api

app = App("revenue_dashboard")

STRIPE_API_KEY = Secret("STRIPE_API_KEY")
DASHBOARD_KEY = Secret("REVENUE_DASHBOARD_KEY")

# A map key written without a ttl expires after seven days, so a ledger no
# sync has refreshed for a week disappears and the page shows no numbers.
LEDGER = Map("revenue-dashboard")

image = Image.from_uv(".")
sync_image = Image.from_uv(".", groups=["sync"])


@app.function(
    image=sync_image,
    cron=f"*/{SYNC_MINUTES} * * * *",
    cpu=0.25,
    memory="256Mi",
    timeout_seconds=300,
    retries=2,
    retry_delay_seconds=30,
    secrets=[STRIPE_API_KEY.name],
)
def sync_revenue() -> Ledger:
    from revenue_dashboard.payments import list_transactions

    fetch = partial(list_transactions, os.environ[STRIPE_API_KEY.name])
    return refresh_ledger(LEDGER, fetch=fetch, now=datetime.now(UTC))


api = create_api(LEDGER, DASHBOARD_KEY.name)
dashboard = app.asgi(
    name="dashboard",
    image=image,
    cpu=0.25,
    memory="256Mi",
    concurrent_requests=8,
    keep_warm_seconds=60,
    # A browser can't send a platform token, so the dashboard key guards every route instead.
    authorized=False,
    secrets=[DASHBOARD_KEY.name],
)(api)
