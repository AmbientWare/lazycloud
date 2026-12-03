from urllib.parse import urlencode

import pytest
from lazycloud.session.agent_login import (
    BrowserRequests,
    OpenCodeLoginUrls,
    callback_address,
)
from lazycloud.session.ssh import SshSetupError


@pytest.mark.parametrize(
    ("redirect", "forwarded"),
    [
        ("http://localhost:1455/auth/callback", ("localhost", 1455)),
        ("http://127.0.0.1:1455/auth/callback", ("127.0.0.1", 1455)),
        ("http://[::1]:1455/auth/callback", ("::1", 1455)),
        ("http://192.168.1.10:1455/callback", None),
        ("http://localhost.attacker.example:1455/callback", None),
        ("http://localhost:22/callback", None),
        ("http://localhost:99999/callback", None),
        ("http://user@localhost:1455/callback", None),
    ],
)
def test_browser_callback_forwards_only_to_loopback_on_an_unprivileged_port(
    redirect: str, forwarded: tuple[str, int] | None
) -> None:
    url = "https://auth.example/authorize?" + urlencode({"redirect_uri": redirect})
    if forwarded is None:
        with pytest.raises(SshSetupError):
            callback_address(url)
    else:
        assert callback_address(url) == forwarded


def test_a_login_url_from_the_devbox_is_opened_whole_and_never_printed() -> None:
    requests = BrowserRequests("session")
    url = "https://auth.example/authorize?state=private-session-state"
    payload = b"before" + requests.prefix + url.encode() + b"\x07after"
    output = bytearray()
    urls: list[str] = []
    for byte in payload:
        emitted, opened = requests.feed(bytes([byte]))
        output.extend(emitted)
        urls.extend(opened)
    assert bytes(output) == b"beforeafter"
    assert urls == [url]

    opencode = OpenCodeLoginUrls()
    url = "https://auth.example/authorize?redirect_uri=http%3A%2F%2Flocalhost%3A1455"
    assert opencode.feed(b"Help: https://example.com\n\x1b[36mGo to: " + url[:20].encode()) == []
    assert opencode.feed(url[20:].encode() + b"\x1b[0m\r\n") == [url]
