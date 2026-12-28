from __future__ import annotations

import posixpath
import shlex
import time
from collections.abc import Iterable, Mapping, Sequence
from dataclasses import dataclass, field
from typing import TYPE_CHECKING, Any

from pydantic import BaseModel, ValidationError

from lazycloud.abstractions.sandbox_process import SANDBOX_DIR, SandboxProcess
from lazycloud.aio import AsyncTwin, threaded
from lazycloud.exceptions import SandboxFileError, SandboxProcessError
from lazycloud.results import ProcessInfo

if TYPE_CHECKING:
    from lazycloud.abstractions.sandbox import SandboxInstance

READY_TIMEOUT_SECONDS = 30.0
INFO_TIMEOUT_SECONDS = 5.0
READY_POLL_SECONDS = 0.5


class _ComposeFile(BaseModel):
    services: dict[str, Any] | None = None


@dataclass(slots=True)
class SandboxDocker:
    """Docker in a sandbox that has it.

    Its commands wait for the daemon to be up, and return once docker exited,
    whatever its exit code.
    """

    _sandbox: SandboxInstance = field(repr=False)
    _ready: bool = field(default=False, init=False, repr=False)

    def run(
        self,
        image: str,
        command: str | Sequence[str] | None = None,
        *,
        name: str | None = None,
        detach: bool = False,
        remove: bool = False,
        ports: Mapping[int | str, int | str] | None = None,
        env: Mapping[str, str] | None = None,
        volumes: Mapping[str, str] | None = None,
        cwd: str = SANDBOX_DIR,
    ) -> ProcessInfo:
        """Run a container; a command given as one text runs in its shell.

        With `detach` it keeps running and the output is its id. `ports` maps ports
        of the sandbox to ports of the container, and `volumes` paths or volumes of
        the sandbox to paths of the container.
        """
        args = ["run", *_flags({"--detach": detach, "--rm": remove})]
        if name:
            args += ["--name", name]
        args += _pairs("--publish", ":", ports)
        args += _pairs("--env", "=", env)
        args += _pairs("--volume", ":", volumes)
        args.append(image)
        if isinstance(command, str):
            args += ["sh", "-lc", command] if command else []
        else:
            args += command or ()
        return self._docker(args, cwd=cwd)

    def exec(self, container: str, *command: str) -> ProcessInfo:
        """Run a command, one argument for each of its words, in a running container."""
        return self._docker(["exec", container, *command])

    def ps(self, *, all: bool = False) -> ProcessInfo:
        return self._docker(["ps", *_flags({"--all": all})])

    def logs(self, container: str) -> ProcessInfo:
        return self._docker(["logs", container])

    def stop(self, *containers: str) -> ProcessInfo:
        return self._docker(["stop", *containers])

    def rm(self, *containers: str, force: bool = False) -> ProcessInfo:
        return self._docker(["rm", *_flags({"--force": force}), *containers])

    def images(self) -> ProcessInfo:
        return self._docker(["images"])

    def build(
        self,
        tag: str,
        context: str = ".",
        *,
        dockerfile: str | None = None,
        build_args: Mapping[str, str] | None = None,
        cwd: str = SANDBOX_DIR,
    ) -> ProcessInfo:
        args = ["build", "-t", tag]
        if dockerfile:
            args += ["-f", dockerfile]
        return self._docker([*args, *_pairs("--build-arg", "=", build_args), context], cwd=cwd)

    def pull(self, image: str) -> ProcessInfo:
        return self._docker(["pull", image])

    def push(self, image: str) -> ProcessInfo:
        return self._docker(["push", image])

    def tag(self, source: str, destination: str) -> ProcessInfo:
        return self._docker(["tag", source, destination])

    def rmi(self, *images: str, force: bool = False) -> ProcessInfo:
        return self._docker(["rmi", *_flags({"--force": force}), *images])

    def login(
        self,
        registry: str = "",
        *,
        username: str,
        password: str | None = None,
        password_env: str = "DOCKER_PASSWORD",
    ) -> ProcessInfo:
        """Sign in to a registry, Docker Hub when it is empty.

        Without a password, the sandbox's own variable `password_env` holds it.
        """
        # The password travels in the environment: arguments show in the sandbox's process list.
        registry_arg = f" {shlex.quote(registry)}" if registry else ""
        script = (
            f'printf %s "${{{password_env}}}" | docker login{registry_arg} '
            f"--username {shlex.quote(username)} --password-stdin"
        )
        self._wait_ready()
        return self._sandbox.run(
            ["sh", "-lc", script],
            env={password_env: password} if password is not None else None,
        )

    def volume_create(self, name: str) -> ProcessInfo:
        return self._docker(["volume", "create", name])

    def volume_ls(self) -> ProcessInfo:
        return self._docker(["volume", "ls"])

    def volume_rm(self, *names: str) -> ProcessInfo:
        return self._docker(["volume", "rm", *names])

    def compose(self, file: str = "docker-compose.yml", *, cwd: str = SANDBOX_DIR) -> ComposeStack:
        """The stack a compose file of the sandbox describes. It starts nothing."""
        return ComposeStack(file, cwd, self)

    @property
    def aio(self) -> AsyncSandboxDocker:
        return AsyncSandboxDocker(self)

    def _docker(self, args: Iterable[str], *, cwd: str = SANDBOX_DIR) -> ProcessInfo:
        self._wait_ready()
        return self._sandbox.run(["docker", *args], cwd=cwd)

    def _start(self, args: Iterable[str], *, cwd: str) -> SandboxProcess:
        self._wait_ready()
        return self._sandbox.start(["docker", *args], cwd=cwd)

    def _wait_ready(self) -> None:
        deadline = time.monotonic() + READY_TIMEOUT_SECONDS
        while not self._ready:
            try:
                asked = self._sandbox.run(["docker", "info"], timeout=INFO_TIMEOUT_SECONDS)
                self._ready = asked.exit_code == 0
                problem = asked.stderr or asked.stdout
            except SandboxProcessError as exc:
                problem = str(exc)
            if self._ready:
                return
            if time.monotonic() >= deadline:
                raise SandboxProcessError(
                    f"the sandbox's docker daemon is not ready: {problem.strip()}",
                    container_id=self._sandbox.id,
                    command="docker info",
                )
            time.sleep(READY_POLL_SECONDS)


@dataclass(frozen=True, slots=True)
class ComposeStack:
    """What a compose file of a sandbox describes; `file` is seen from `cwd`."""

    file: str
    cwd: str
    _docker: SandboxDocker = field(repr=False)

    def up(self, *, attach: bool = False, build: bool = False) -> ProcessInfo:
        """Start the services; with `attach`, wait until they stopped."""
        return self._compose("up", _flags({"--detach": not attach, "--build": build}))

    def down(self, *, volumes: bool = False, remove_orphans: bool = False) -> ProcessInfo:
        """Stop the services and delete their containers."""
        return self._compose(
            "down", _flags({"--volumes": volumes, "--remove-orphans": remove_orphans})
        )

    def build(self, *, no_cache: bool = False, pull: bool = False) -> ProcessInfo:
        return self._compose("build", _flags({"--no-cache": no_cache, "--pull": pull}))

    def logs(self, service: str | None = None, *, tail: int | None = None) -> ProcessInfo:
        """What the services, or one of them, printed; with `tail`, only the last lines."""
        return self._compose("logs", _log_args(service, tail))

    def follow_logs(self, service: str | None = None, *, tail: int | None = None) -> SandboxProcess:
        """A process that prints what the services print until it is killed or they stop."""
        args = ["compose", "-f", self.file, "logs", "--follow", *_log_args(service, tail)]
        return self._docker._start(args, cwd=self.cwd)

    def ps(self) -> ProcessInfo:
        return self._compose("ps", [])

    def services(self) -> list[str]:
        """The names of the services in the compose file, sorted."""
        import yaml

        path = posixpath.join(self.cwd, self.file)
        sandbox = self._docker._sandbox
        text = sandbox.files.read(path)
        try:
            described = _ComposeFile.model_validate(yaml.safe_load(text) or {})
        except (ValidationError, yaml.YAMLError) as exc:
            raise SandboxFileError(
                f"read compose file {path}: {exc}",
                container_id=sandbox.id,
                operation="read compose file",
                path=path,
            ) from exc
        return sorted(described.services or ())

    @property
    def aio(self) -> AsyncComposeStack:
        return AsyncComposeStack(self)

    def _compose(self, command: str, args: Iterable[str]) -> ProcessInfo:
        return self._docker._docker(["compose", "-f", self.file, command, *args], cwd=self.cwd)


class AsyncSandboxDocker(AsyncTwin[SandboxDocker]):
    __slots__ = ()

    run = threaded(SandboxDocker.run)
    exec = threaded(SandboxDocker.exec)
    ps = threaded(SandboxDocker.ps)
    logs = threaded(SandboxDocker.logs)
    stop = threaded(SandboxDocker.stop)
    rm = threaded(SandboxDocker.rm)
    images = threaded(SandboxDocker.images)
    build = threaded(SandboxDocker.build)
    pull = threaded(SandboxDocker.pull)
    push = threaded(SandboxDocker.push)
    tag = threaded(SandboxDocker.tag)
    rmi = threaded(SandboxDocker.rmi)
    login = threaded(SandboxDocker.login)
    volume_create = threaded(SandboxDocker.volume_create)
    volume_ls = threaded(SandboxDocker.volume_ls)
    volume_rm = threaded(SandboxDocker.volume_rm)

    def compose(
        self, file: str = "docker-compose.yml", *, cwd: str = SANDBOX_DIR
    ) -> AsyncComposeStack:
        return self._twin.compose(file, cwd=cwd).aio


class AsyncComposeStack(AsyncTwin[ComposeStack]):
    __slots__ = ()

    up = threaded(ComposeStack.up)
    down = threaded(ComposeStack.down)
    build = threaded(ComposeStack.build)
    logs = threaded(ComposeStack.logs)
    follow_logs = threaded(ComposeStack.follow_logs)
    ps = threaded(ComposeStack.ps)
    services = threaded(ComposeStack.services)


def _log_args(service: str | None, tail: int | None) -> list[str]:
    args = [] if tail is None else ["--tail", str(tail)]
    return [*args, service] if service else args


def _flags(flags: Mapping[str, bool]) -> list[str]:
    return [flag for flag, on in flags.items() if on]


def _pairs(
    option: str, separator: str, values: Mapping[int | str, int | str] | Mapping[str, str] | None
) -> list[str]:
    return [
        word
        for key, value in (values or {}).items()
        for word in (option, f"{key}{separator}{value}")
    ]


__all__ = ["AsyncComposeStack", "AsyncSandboxDocker", "ComposeStack", "SandboxDocker"]
