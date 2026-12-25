from enum import StrEnum

DEFAULT_ENDPOINT_METHODS = ("GET", "POST")


class DeploymentKind(StrEnum):
    Function = "function"
    Endpoint = "endpoint"
    Web = "web"
    Pod = "pod"
    Sandbox = "sandbox"


__all__ = [
    "DEFAULT_ENDPOINT_METHODS",
    "DeploymentKind",
]
