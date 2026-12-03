"""Purchase requests in a map, one key per request."""

import secrets
import threading
from datetime import datetime

from lazycloud import Map

from purchase_approvals.access import Person
from purchase_approvals.models import (
    PurchaseRequest,
    Refusal,
    Submission,
    UnknownRequest,
    Verdict,
)

MAX_REQUESTS = 100


class LedgerFull(Refusal):
    pass


class Ledger:
    def __init__(self, requests: Map) -> None:
        self._requests = requests
        self._deciding = threading.Lock()

    def newest_first(self) -> list[PurchaseRequest]:
        """Every request in the map. One that expires while listing is skipped."""
        found = (self._requests.get(key) for key in self._requests)
        return sorted(
            (PurchaseRequest.model_validate(value) for value in found if value is not None),
            key=lambda request: request.submitted_at,
            reverse=True,
        )

    def submit(self, submission: Submission, by: Person, at: datetime) -> PurchaseRequest:
        if len(self._requests) >= MAX_REQUESTS:
            raise LedgerFull(
                f"the list holds {MAX_REQUESTS} requests; a decided one leaves after seven days"
            )
        request = PurchaseRequest(
            id=secrets.token_hex(6),
            requested_by=by.name,
            submitted_at=at,
            **submission.model_dump(),
        )
        self._requests.set(request.id, request.model_dump(mode="json"), ttl=0)
        return request

    def decide(
        self, request_id: str, verdict: Verdict, by: Person, at: datetime
    ) -> PurchaseRequest:
        # A map has no compare-and-set, so this lock is what stops two approvers
        # from both deciding one request. It holds only while one container
        # serves the app.
        with self._deciding:
            stored = self._requests.get(request_id)
            if stored is None:
                raise UnknownRequest("no such request; a decided one leaves after seven days")
            decided = PurchaseRequest.model_validate(stored).decide(verdict, by, at)
            # Without ttl=0 the key takes the map's seven-day expiry.
            self._requests.set(request_id, decided.model_dump(mode="json"))
        return decided
