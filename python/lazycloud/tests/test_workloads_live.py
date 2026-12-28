from __future__ import annotations

import json
import os
import shutil
import subprocess
import uuid
from pathlib import Path
from typing import Any
from uuid import UUID

import pytest
from lazycloud.abstractions.shell import shell_of_release
from lazycloud.session.ssh import current_cli_command
from lazycloud.terminal_shell import InteractiveShell

from lazycloud import Disk
from tests.cli import invoke_cli
from tests.live import until_free
from tests.project import import_project
from tests.terminal import ScriptedTerminal

pytestmark = pytest.mark.usefixtures("live", "isolated_imports")
_START_SECONDS = 600.0


POD_APP = """\
import lazycloud

app = lazycloud.App("{app}")
web = app.pod("web", command=["sleep", "infinity"], cpu=0.25)
"""


def test_a_shell_runs_what_is_typed_and_ends_with_its_exit_code(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    app = f"pods_{uuid.uuid4().hex[:8]}"
    web = import_project(tmp_path, monkeypatch, app, POD_APP.format(app=app)).web
    try:
        web.deploy()
        terminal = ScriptedTerminal([b"echo shell-$((6*7))\n", b"exit 7\n"])
        status = shell_of_release(
            web._client, UUID(web.prepare()), interactive=InteractiveShell(terminal=terminal)
        )
        assert status == 7
        assert b"shell-42" in terminal.written
    finally:
        web.delete()


DEVBOX_APP = """\
import lazycloud

app = lazycloud.App("{app}")

box = app.devbox(
    "{name}",
    image=lazycloud.Image(),
    root_disk="10Gi",
    cpu=1,
    memory="1Gi",
    agents=[],
    keep_warm=120,
)
"""


@pytest.mark.skipif(shutil.which("ssh") is None, reason="needs an OpenSSH client")
def test_ssh_config_makes_plain_ssh_reach_a_devbox(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    suffix = uuid.uuid4().hex[:8]
    app, name = f"devboxes_{suffix}", f"box-{suffix}"
    module = import_project(tmp_path, monkeypatch, app, DEVBOX_APP.format(app=app, name=name))
    monkeypatch.setenv("HOME", str(tmp_path))
    try:
        module.box.deploy()

        configured = invoke_cli("--json", "ssh-config", name, "--app", app)
        assert configured.exit_code == 0, configured.output
        payload: dict[str, Any] = json.loads(configured.stdout)
        (alias,) = payload["hosts"]
        ssh = subprocess.run(
            ["ssh", "-F", payload["config"], "-o", "BatchMode=yes", alias, "true"],
            capture_output=True,
            text=True,
            timeout=_START_SECONDS,
            env=os.environ.copy(),
        )
        assert ssh.returncode == 0, ssh.stderr

        devbox_ssh = subprocess.run(
            [
                *current_cli_command(),
                "ssh",
                name,
                "--app",
                app,
                "--",
                "-o",
                "BatchMode=yes",
                "echo",
                "devbox-ok",
            ],
            capture_output=True,
            text=True,
            timeout=_START_SECONDS,
            env=os.environ.copy(),
        )
        assert (devbox_ssh.returncode, devbox_ssh.stdout.strip()) == (0, "devbox-ok"), (
            devbox_ssh.stderr
        )
    finally:
        module.box.delete()
        until_free(lambda: Disk(name).delete())
