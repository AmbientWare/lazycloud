import json
from datetime import datetime

from lazycloud._shared.http.errors import HttpApiError
from lazycloud_clients import conformance, conformance_reference

placed = datetime.fromisoformat("2026-01-02T03:04:05+02:00")
receipt = conformance.receipt
line = receipt.Line(sku="a", quantity=2, price=1.25)
bill = receipt.remote(receipt.Order(id="o-1", lines=[line], placed_at=placed, priority="high"))
shelved = conformance.site.shelve(shelf="a/b", tags=["x", "y"], body={"name": "lamp", "size": "L"})
stamp = conformance.site.stamp(
    at=placed, fresh=True, since=placed, exact=False, x_seen=placed, x_quiet=True
)
try:
    conformance.greet.request(times=0)
    failed = 0
except HttpApiError as error:
    failed = error.status_code

print(
    json.dumps(
        {
            "receipt": [bill.order, bill.total, bill.placed_at == placed, bill.priority, bill.note],
            "contents": conformance.contents.remote(b"\x89\xff\x00"),
            "total": conformance_reference.total.remote(1, 2, 3),
            "greet": conformance.greet.request(name="ada"),
            "stamp": stamp.model_dump(),
            "shelve": shelved.model_dump(),
            "failed": failed,
        }
    )
)
