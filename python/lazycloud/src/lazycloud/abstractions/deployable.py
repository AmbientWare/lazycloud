from __future__ import annotations

from functools import cached_property
from pathlib import Path
from typing import TYPE_CHECKING

from lazycloud.control import (
    DEPLOY_TIMEOUT_SECONDS,
    ApiConnection,
    api_session,
    workloads_client,
)
from lazycloud.env import refuse_on_import

if TYPE_CHECKING:
    from lazycloud.clients.workloads import WorkloadsClient
    from lazycloud.contracts.api import Release
    from lazycloud.programs import WorkloadDefinition
    from lazycloud.results import Deployment


class _Defined:
    _workspace: str | None
    _definition: WorkloadDefinition


class Preparable(_Defined):
    _connection: ApiConnection

    def prepare(self) -> str:
        """Upload the working tree and return the id of the release that runs it.

        What this process then calls or starts runs on that release until it is
        prepared again.
        """
        client, release = _release_working_tree(self._definition, self._workspace)
        self._releases[client.api.endpoint, client.workspace] = release.id
        return release.id

    def _working_release(self) -> str:
        client, workspace = self._connection.session(self._workspace)
        if (client.endpoint, workspace) not in self._releases:
            self.prepare()
        return self._releases[client.endpoint, workspace]

    @cached_property
    def _releases(self) -> dict[tuple[str, str], str]:
        return {}


class Deployable(_Defined):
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

        client, release = _release_working_tree(self._definition, self._workspace)
        return shell_of_release(client, release.id, sync_dir=sync_dir)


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


def _release_working_tree(
    definition: WorkloadDefinition, workspace: str | None
) -> tuple[WorkloadsClient, Release]:
    from lazycloud.session.deployment import prepare_release
    from lazycloud.terminal import sdk_terminal

    refuse_on_import("preparing a release")
    client = workloads_client(workspace, timeout_seconds=DEPLOY_TIMEOUT_SECONDS)
    release = prepare_release(
        definition, client=client.api, workspace=client.workspace, terminal=sdk_terminal()
    )
    return client, release


__all__ = ["Deployable", "Preparable", "Previewable"]
