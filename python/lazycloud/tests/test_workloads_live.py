from __future__ import annotations

import json
import os
import shutil
import subprocess
import uuid
from pathlib import Path
from typing import Any
from uuid import UUID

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
    keep_warm=60,
)
"""


def test_a_pod_deploys_answers_on_its_url_scales_and_starts_instances(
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

        instance = web.create(timeout_seconds=120)
        ready = client.connect(UUID(instance.container_id), wait_seconds=60)
        assert ready.state is ContainerState.ready
        assert instance.terminate() is True

        def stopped() -> bool:
            container = client.api.get_container(client.workspace, UUID(instance.container_id))
            return container.state is ContainerState.stopped

        eventually(stopped, seconds=120)

        terminal = ScriptedTerminal([b"echo shell-$((6*7))\n", b"exit 7\n"])
        shell = Shell(interactive_shell=InteractiveShell(terminal=terminal))
        session = shell.create_standalone(web.stub_id)
        assert shell.connect(session) == 7
        assert b"shell-42" in terminal.written
    finally:
        web.delete()


SANDBOX_APP = """\
import lazycloud

app = lazycloud.App("{app}")

box = app.sandbox(name="scratch", keep_warm_seconds=300)
"""


def test_a_sandbox_runs_processes_and_files_and_controls_its_network(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    app = f"sandboxes_{uuid.uuid4().hex[:8]}"
    module = import_project(tmp_path, monkeypatch, app, SANDBOX_APP.format(app=app))
    sandbox = module.box.create(timeout_seconds=_START_SECONDS)
    try:
        result = sandbox.run("echo hello", timeout_seconds=60)
        assert (result.exit_code, result.stdout) == (0, "hello\n")
        assert sandbox.run(["sh", "-c", "exit 3"]).exit_code == 3

        sleeper = sandbox.process.exec("sleep", "300")
        assert sleeper.pid in {item.pid for item in sandbox.list_processes()}
        sleeper.kill()
        assert sleeper.wait(timeout=30) == 128 + 15

        local = tmp_path / "upload.txt"
        local.write_text("alpha beta\nbeta\n", encoding="utf-8")
        fs = sandbox.fs
        fs.create_directory("data/nested")
        fs.upload_file(local, "data/notes.txt")
        assert fs.stat_file("data/notes.txt").size == local.stat().st_size
        assert {item.name for item in fs.list_files("data")} == {"nested", "notes.txt"}
        found = fs.find_in_files("data", "beta")
        assert [(r.path.rsplit("/", 1)[-1], len(r.matches)) for r in found] == [("notes.txt", 2)]
        fs.replace_in_files("data", "beta", "gamma")
        fs.download_file("data/notes.txt", tmp_path / "back.txt")
        assert (tmp_path / "back.txt").read_text(encoding="utf-8") == "alpha gamma\ngamma\n"
        fs.delete_file("data/notes.txt")
        fs.delete_directory("data")
        assert "data" not in {item.name for item in fs.list_files(".")}

        sandbox.process.exec("python3", "-m", "http.server", "8000")
        url = sandbox.expose_port(8000)
        assert sandbox.list_urls() == {8000: url}
        eventually(lambda: _answers(url), seconds=120)

        policy = sandbox.update_network_permissions(block_network=True)
        assert policy.block_network is True
        blocked = sandbox.run(
            [
                "python3",
                "-c",
                "import urllib.request; urllib.request.urlopen('https://1.1.1.1', timeout=5)",
            ]
        )
        assert blocked.exit_code != 0
        assert sandbox.network_permissions().block_network is True
        assert sandbox.update_network_permissions().block_network is False

        sandbox.update_ttl(120)
    finally:
        assert sandbox.terminate() is True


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
