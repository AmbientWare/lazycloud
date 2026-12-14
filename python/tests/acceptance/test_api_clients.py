from __future__ import annotations

import json
import urllib.error
import urllib.request

import pytest

from tests.live import ENDPOINT, TOKEN

pytestmark = pytest.mark.usefixtures("live")


@pytest.mark.parametrize(
    ("authorized", "status", "field"),
    [(True, 200, "user"), (False, 401, "code")],
    ids=["with a token", "without a token"],
)
def test_a_plain_urllib_client_gets_json_from_the_api(
    authorized: bool, status: int, field: str
) -> None:
    request = urllib.request.Request(f"{ENDPOINT}/v1/me")
    if authorized:
        request.add_header("Authorization", f"Bearer {TOKEN}")
    try:
        with urllib.request.urlopen(request, timeout=30) as response:
            got, content_type, body = (
                response.status,
                response.headers.get_content_type(),
                response.read(),
            )
    except urllib.error.HTTPError as error:
        got, content_type, body = error.code, error.headers.get_content_type(), error.read()
    assert (got, content_type) == (status, "application/json"), body[:300]
    assert field in json.loads(body)
