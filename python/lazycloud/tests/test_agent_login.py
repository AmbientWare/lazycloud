import os
import pty
import subprocess
from pathlib import Path
from urllib.parse import urlencode

import pytest
from lazycloud.agent_harness import AgentHarness
from lazycloud.session.agent_login import (
    BrowserRequests,
    OpenCodeLoginUrls,
    callback_address,
    login_shell_command,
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


def test_a_login_on_a_devbox_with_no_earlier_login_reports_only_that_it_did_not_sign_in(
    tmp_path: Path,
) -> None:
    tools = tmp_path / "bin"
    tools.mkdir()
    for name in ("claude", "node"):
        (tools / name).write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
        (tools / name).chmod(0o755)
    terminal, devbox_terminal = pty.openpty()
    try:
        result = subprocess.run(
            login_shell_command(AgentHarness.ClaudeCode, "nonce"),
            shell=True,
            env={"HOME": str(tmp_path), "PATH": f"{tools}:{os.environ['PATH']}"},
            stdin=devbox_terminal,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.PIPE,
            text=True,
            check=False,
        )
    finally:
        os.close(terminal)
        os.close(devbox_terminal)

    assert (result.returncode, result.stderr) == (11, "")
