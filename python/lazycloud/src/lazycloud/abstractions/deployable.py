from __future__ import annotations

from pathlib import Path
from typing import TYPE_CHECKING

from lazycloud.control import api_session, resolve_control_client_config, workloads_client
from lazycloud.env import refuse_on_import

if TYPE_CHECKING:
    from lazycloud.contracts.api import Release
    from lazycloud.programs import WorkloadDefinition
    from lazycloud.results import Deployment

DEPLOY_TIMEOUT_SECONDS = 60.0


class Deployable:
    """What a workload that is deployed on its own can do."""

    _workspace: str | None
    _definition: WorkloadDefinition

    def deploy(self, *, source_root: str | Path | None = None) -> Deployment:
        """Deploy this workload into its app without touching the app's other workloads.

        `source_root` is the folder its code is in, by default the current one.
        """
        from lazycloud.programs import AppFunctions
        from lazycloud.session.deployment import deploy_functions
        from lazycloud.terminal import sdk_terminal

        client, workspace = api_session(self._workspace, timeout_seconds=DEPLOY_TIMEOUT_SECONDS)
        definition = self._definition
        return deploy_functions(
            [AppFunctions(app=definition.app, functions=(definition,))],
            client=client,
            workspace=workspace,
            source_root=source_root,
            terminal=sdk_terminal(),
        )[0]

    def shell(self, *, sync_dir: str | None = None) -> int:
        """Open a shell in a new container of the working tree and return its exit status.

        The container stops when the shell ends. `sync_dir` is a local folder copied
        into it and kept up to date meanwhile.
        """
        from lazycloud.abstractions.shell import shell_of_release

        release = self._prepared()
        client = workloads_client(resolve_control_client_config(workspace=self._workspace))
        return shell_of_release(client, release.id, sync_dir=sync_dir)

    def _prepared(self) -> Release:
        from lazycloud.session.deployment import prepare_release
        from lazycloud.terminal import sdk_terminal

        refuse_on_import("preparing a release")
        client, workspace = api_session(self._workspace, timeout_seconds=DEPLOY_TIMEOUT_SECONDS)
        return prepare_release(
            self._definition, client=client, workspace=workspace, terminal=sdk_terminal()
        )


class Previewable(Deployable):
    def serve(self, *, timeout: int = 0, sync_dir: str | None = None) -> None:
        """Run a preview that follows the working tree until Ctrl+C.

        Calls and requests from this machine go to the preview while it runs. It
        stops after `timeout` seconds, unless that is 0. `sync_dir` is the folder it
        follows, by default the current one.
        """
        from lazycloud.abstractions.serve import serve_workload
        from lazycloud.terminal import sdk_terminal

        serve_workload(
            self._definition,
            timeout=timeout,
            sync_dir=sync_dir,
            workspace=self._workspace,
            terminal=sdk_terminal(),
        )


__all__ = ["Deployable", "Previewable"]
