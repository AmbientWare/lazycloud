from __future__ import annotations

from dataclasses import dataclass
from typing import TypeVar

from pydantic import BaseModel

from lazycloud.clients.api import ApiClient, _path, _query, pages, workspace_path
from lazycloud.contracts.api import (
    AwsConnection,
    AwsConnectionAuthorization,
    AwsConnectionEnvelope,
    AwsConnectionRequest,
    AwsForgetResult,
    AwsReconnectRequest,
    ComputeInstance,
    ComputeInstancePage,
    ComputeSummary,
    ComputeWorkload,
    ComputeWorkloadPage,
    Machine,
    MachineJoinCommand,
    MachineJoinRequest,
    MachinePage,
    MachineUpdate,
)

PageT = TypeVar("PageT", bound=BaseModel)

_PAGE_LIMIT = 100


@dataclass
class ComputeApi:
    api: ApiClient

    def summary(self, workspace: str) -> ComputeSummary:
        return self.api._send(ComputeSummary, "GET", workspace_path(workspace, "compute"))

    def workloads(self, workspace: str) -> list[ComputeWorkload]:
        path = workspace_path(workspace, "compute", "workloads")
        return [
            item
            for page in pages(lambda cursor: self._page(ComputeWorkloadPage, path, cursor))
            for item in page.workloads
        ]

    def machines(self, workspace: str) -> list[Machine]:
        path = workspace_path(workspace, "machines")
        return [
            item
            for page in pages(lambda cursor: self._page(MachinePage, path, cursor))
            for item in page.machines
        ]

    def instances(self) -> list[ComputeInstance]:
        return [
            item
            for page in pages(
                lambda cursor: self._page(ComputeInstancePage, "/v1/compute/instances", cursor)
            )
            for item in page.instances
        ]

    def aws_connection(self) -> AwsConnection | None:
        return self.api._send(AwsConnectionEnvelope, "GET", "/v1/aws-connection").connection

    def connect_aws(self, request: AwsConnectionRequest) -> AwsConnectionAuthorization:
        return self.api._send(
            AwsConnectionAuthorization, "POST", "/v1/aws-connection", body=request
        )

    def disconnect_aws(self) -> AwsConnection | None:
        return self.api._send(AwsConnectionEnvelope, "DELETE", "/v1/aws-connection").connection

    def validate_aws(self) -> AwsConnection:
        return self.api._send(AwsConnection, "POST", "/v1/aws-connection/validate")

    def reconnect_aws(self, request: AwsReconnectRequest) -> AwsConnectionAuthorization:
        return self.api._send(
            AwsConnectionAuthorization, "POST", "/v1/aws-connection/reconnect", body=request
        )

    def cancel_aws_reconnect(self) -> AwsConnection:
        return self.api._send(AwsConnection, "DELETE", "/v1/aws-connection/reconnect")

    def retry_aws(self) -> AwsConnection:
        return self.api._send(AwsConnection, "POST", "/v1/aws-connection/retry")

    def forget_aws(self) -> AwsForgetResult:
        return self.api._send(AwsForgetResult, "POST", "/v1/aws-connection/forget")

    def join_command(self, request: MachineJoinRequest) -> MachineJoinCommand:
        return self.api._send(MachineJoinCommand, "POST", "/v1/machines/join-command", body=request)

    def update_machine(self, machine: str, update: MachineUpdate) -> Machine:
        return self.api._send(Machine, "PATCH", _path("v1", "machines", machine), body=update)

    def remove_machine(self, machine: str) -> None:
        self.api._send(None, "DELETE", _path("v1", "machines", machine))

    def _page(self, model: type[PageT], path: str, cursor: str | None) -> PageT:
        return self.api._send(model, "GET", path, params=_query(limit=_PAGE_LIMIT, cursor=cursor))


__all__ = ["ComputeApi"]
