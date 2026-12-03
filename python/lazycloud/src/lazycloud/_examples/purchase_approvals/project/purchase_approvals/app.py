"""Purchase requests that an approver decides, with a Slack message for each decision.

Store the secrets with `uv run python -m purchase_approvals.configure`, then
deploy with `uv run lazycloud deploy purchase_approvals.app:app`.
"""

import os

from lazycloud import App, Autoscaler, Image, Map, Secret

from purchase_approvals.access import AccessKeys
from purchase_approvals.ledger import Ledger
from purchase_approvals.models import PurchaseRequest
from purchase_approvals.web import create_api

app = App("purchase_approvals")

TEAM_KEY = Secret("PURCHASE_TEAM_KEY")
APPROVER_KEY = Secret("PURCHASE_APPROVER_KEY")
SLACK_WEBHOOK_URL = Secret("SLACK_WEBHOOK_URL")

REQUESTS = Map("purchase-approvals-requests")

image = Image.from_uv(".")
notify_image = Image.from_uv(".", groups=["notify"])


@app.function(
    name="notify-decision",
    image=notify_image,
    cpu=0.25,
    memory="256Mi",
    timeout_seconds=30,
    retries=3,
    retry_delay_seconds=20,
    secrets=[SLACK_WEBHOOK_URL.name],
)
def notify_decision(request: PurchaseRequest) -> None:
    from purchase_approvals.slack import post_decision

    post_decision(os.environ[SLACK_WEBHOOK_URL.name], request)


def access_keys() -> AccessKeys:
    return AccessKeys(team=os.environ[TEAM_KEY.name], approver=os.environ[APPROVER_KEY.name])


api = create_api(Ledger(REQUESTS), keys=access_keys, notify=notify_decision.spawn)
service = app.asgi(
    name="approvals",
    image=image,
    cpu=0.25,
    memory="256Mi",
    concurrent_requests=8,
    keep_warm_seconds=120,
    # A second container would have its own decision lock, and two approvers
    # could then both decide one request.
    autoscaler=Autoscaler(max_containers=1),
    # A browser cannot send a workspace token, so the two keys guard every route.
    authorized=False,
    secrets=[TEAM_KEY.name, APPROVER_KEY.name],
)(api)
