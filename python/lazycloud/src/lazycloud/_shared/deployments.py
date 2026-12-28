from enum import StrEnum


class DeploymentKind(StrEnum):
    function = "function"
    endpoint = "endpoint"
    web = "web"
    pod = "pod"
    sandbox = "sandbox"


def workload_label(kind: str, name: str) -> str:
    return f"{'web app' if kind == DeploymentKind.web else kind} {name}"


__all__ = ["DeploymentKind", "workload_label"]
