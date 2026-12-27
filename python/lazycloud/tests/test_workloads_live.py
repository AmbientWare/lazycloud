from __future__ import annotations

import json
import os
import shutil
import subprocess
import uuid
from pathlib import Path
from typing import Any

import httpx
import pytest
from lazycloud.abstractions.shell import Shell
from lazycloud.contracts.api import ContainerState
from lazycloud.control import resolve_control_client_config, workloads_client
from lazycloud.session.ssh import current_cli_command
from lazycloud.terminal_shell import InteractiveShell

from lazycloud import Disk
from tests.cli import invoke_cli
from tests.live import eventually, until_free
from tests.project import import_project
from tests.terminal import ScriptedTerminal

pytestmark = pytest.mark.usefixtures("live", "isolated_imports")
_START_SECONDS = 600.0


POD_APP = """\
import lazycloud

app = lazycloud.App("{app}")

web = app.pod(
    name="web",
    command=["python", "-m", "http.server", "8080"],
    ports={{"http": 8080}},
    cpu=0.25,
    keep_warm=60,
)
"""


def test_a_pod_deploys_answers_on_its_url_scales_and_opens_a_shell(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    app = f"pods_{uuid.uuid4().hex[:8]}"
    module = import_project(tmp_path, monkeypatch, app, POD_APP.format(app=app))
    web = module.web
    client = workloads_client(resolve_control_client_config(timeout_seconds=60))
    try:
        deployment = web.deploy()
        (release,) = deployment.releases
        assert release.url, "a pod with ports answers on a URL"

        eventually(lambda: _answers(release.url), seconds=_START_SECONDS)

        scaled = web.scale(2)
        assert scaled.scaling is not None
        assert scaled.scaling.min_containers == 2

        def two_ready() -> bool:
            page = client.api.list_containers(client.workspace, live=True, app=app)
            return sum(c.state is ContainerState.ready for c in page.containers) >= 2

        eventually(two_ready, seconds=_START_SECONDS)

        terminal = ScriptedTerminal([b"echo shell-$((6*7))\n", b"exit 7\n"])
        shell = Shell(interactive_shell=InteractiveShell(terminal=terminal))
        session = shell.create_standalone(web.stub_id)
        assert shell.connect(session) == 7
        assert b"shell-42" in terminal.written
    finally:
        web.delete()


def _answers(url: str) -> bool:
    try:
        return httpx.get(url, timeout=30).status_code == 200
    except httpx.HTTPError:
        return False


DEVBOX_APP = """\
import lazycloud

app = lazycloud.App("{app}")

box = app.devbox(
    "{name}",
    image=lazycloud.Image(),
    disk="10Gi",
    cpu=1,
    memory="1Gi",
    agent_harnesses=[],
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
                "devbox",
                name,
                "ssh",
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

        status = invoke_cli("--json", "devbox", name, "status", "--app", app)
        assert status.exit_code == 0, status.output
        assert json.loads(status.stdout)["name"] == name
    finally:
        module.box.delete()
        until_free(lambda: Disk(name).delete())
