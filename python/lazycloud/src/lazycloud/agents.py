from __future__ import annotations

import re
import shlex
from collections.abc import Iterable, Mapping
from dataclasses import dataclass
from datetime import UTC, datetime, timedelta
from enum import StrEnum
from functools import cache
from urllib.parse import quote

from packaging.version import Version

from lazycloud._shared.image_building.authoring import Architecture
from lazycloud.exceptions import ImageBuildError


class Agent(StrEnum):
    """A coding agent a devbox can install."""

    codex = "codex"
    claude = "claude"
    opencode = "opencode"
    pi = "pi"


@dataclass(frozen=True)
class AgentSystemDependency:
    command: str
    package: str


@dataclass(frozen=True)
class AgentInstallation:
    name: str
    package: str
    login_command: tuple[str, ...]
    credentials: str
    # Exits 0 when signed in and 1 when not. Agents that have one stay open
    # after saving a login, so the devbox login ends them.
    status_command: tuple[str, ...] | None = None
    system_dependencies: tuple[AgentSystemDependency, ...] = ()


AGENT_INSTALLATIONS = {
    Agent.codex: AgentInstallation(
        "Codex",
        "@openai/codex",
        ("codex", "login"),
        "${CODEX_HOME:-$HOME/.codex}/auth.json",
        ("codex", "login", "status"),
        (AgentSystemDependency("ps", "procps"),),
    ),
    Agent.claude: AgentInstallation(
        "Claude Code",
        "@anthropic-ai/claude-code",
        ("claude", "auth", "login"),
        "${CLAUDE_CONFIG_DIR:-$HOME/.claude}/.credentials.json",
        ("claude", "auth", "status"),
    ),
    Agent.opencode: AgentInstallation(
        "OpenCode",
        "opencode-ai",
        ("opencode", "auth", "login"),
        "${XDG_DATA_HOME:-$HOME/.local/share}/opencode/auth.json",
    ),
    Agent.pi: AgentInstallation(
        "Pi",
        "@earendil-works/pi-coding-agent",
        ("pi",),
        "${PI_CODING_AGENT_DIR:-$HOME/.pi/agent}/auth.json",
    ),
}

_STABLE_VERSION = re.compile(r"\d+\.\d+\.\d+")

_NODE_VERSION = "22.23.3"
_NODE_RELEASES = {
    Architecture.amd64: (
        "x64",
        "df450af89261115ef9f9e3830c3eeb2cc9213b63c720b1af623cb5dcbe2e02de",
    ),
    Architecture.arm64: (
        "arm64",
        "a44aeb94849a299b22df10b9e622ec2f605c2183501bc40590705131de7c740f",
    ),
}


# npm serves a release before the platform builds and the releases of other
# packages it needs, which follow within minutes.
_SETTLING = timedelta(days=1)


@dataclass(frozen=True)
class AgentRelease:
    version: str
    published: datetime


@cache
def settled_release(package: str) -> AgentRelease:
    import httpx

    url = f"https://registry.npmjs.org/{quote(package, safe='@')}"
    settled_before = datetime.now(UTC) - _SETTLING
    try:
        response = httpx.get(url, timeout=30, follow_redirects=True)
        response.raise_for_status()
        listing = response.json()
        latest = Version(listing["dist-tags"]["latest"])
        settled = [
            AgentRelease(version, published)
            for version, manifest in listing["versions"].items()
            if _STABLE_VERSION.fullmatch(version)
            and not manifest.get("deprecated")
            and Version(version) <= latest
            and (published := datetime.fromisoformat(listing["time"][version])) <= settled_before
        ]
    except (httpx.HTTPError, AttributeError, KeyError, TypeError, ValueError) as exc:
        raise ImageBuildError(
            f"could not read the releases of {package} from the npm registry: {exc}"
        ) from exc
    if not settled:
        raise ImageBuildError(f"the npm registry has no settled release of {package}")
    return max(settled, key=lambda release: Version(release.version))


def _npm_install(releases: Mapping[str, AgentRelease]) -> str:
    packages = shlex.join(f"{package}@{release.version}" for package, release in releases.items())
    settled = max(release.published for release in releases.values()) + _SETTLING
    # npm resolves dependencies as the registry was at one moment, which can
    # fall inside another package's release; half a day earlier does not fall
    # inside the same one.
    return " || ".join(
        f"npm install --global --no-audit --no-fund --before={moment:%Y-%m-%dT%H:%M:%SZ} {packages}"
        for moment in (settled, settled - _SETTLING / 2)
    )


def agent_install_commands(agents: Iterable[Agent], architecture: Architecture) -> list[str]:
    selected = tuple(dict.fromkeys(Agent(item) for item in agents))
    if not selected:
        return []
    node_arch, checksum = _NODE_RELEASES[architecture]
    archive = f"node-v{_NODE_VERSION}-linux-{node_arch}.tar.xz"
    packages = [AGENT_INSTALLATIONS[item].package for item in selected]
    system_packages = shlex.join(
        dict.fromkeys(
            dependency.package
            for item in selected
            for dependency in AGENT_INSTALLATIONS[item].system_dependencies
        )
    )
    return [
        "command -v apt-get >/dev/null || "
        "{ echo 'Installing an agent requires a Debian or Ubuntu image' >&2; exit 1; }; "
        "apt-get update && "
        "DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends "
        f"ca-certificates curl git xz-utils libstdc++6 libatomic1 {system_packages} "
        "&& rm -rf /var/lib/apt/lists/*",
        "set -eu; agent_install_dir=$(mktemp -d); "
        "trap 'rm -rf \"$agent_install_dir\"' EXIT; "
        "curl --fail --silent --show-error --location "
        f"https://nodejs.org/dist/v{_NODE_VERSION}/{archive} "
        '-o "$agent_install_dir/node.tar.xz"; '
        f'echo "{checksum}  $agent_install_dir/node.tar.xz" | sha256sum --check; '
        'tar -xJf "$agent_install_dir/node.tar.xz" -C /usr/local --strip-components=1',
        _npm_install({package: settled_release(package) for package in packages}),
    ]


__all__ = ["AGENT_INSTALLATIONS", "Agent", "AgentInstallation", "agent_install_commands"]
