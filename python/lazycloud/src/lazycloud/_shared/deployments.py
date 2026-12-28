from enum import StrEnum


class DeploymentKind(StrEnum):
    Function = "function"
    Endpoint = "endpoint"
    Web = "web"
    Pod = "pod"
    Sandbox = "sandbox"


__all__ = ["DeploymentKind"]
