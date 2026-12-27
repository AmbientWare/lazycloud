from __future__ import annotations

import os
import shutil
import subprocess
from collections.abc import Collection, Mapping, Sequence
from pathlib import Path
from tempfile import TemporaryDirectory
from typing import TYPE_CHECKING

from lazycloud.exceptions import ProgramError
from lazycloud.programs import AppFunctions
from lazycloud.programs.manifest import describe_program

if TYPE_CHECKING:
    from lazycloud._shared.image_building.authoring import LinuxArchitecture
    from lazycloud.terminal import Terminal

PROGRAM_PATH = ".lazycloud/app"
_INSTALL_GO = "Install Go from https://go.dev/dl and make sure go is on your PATH."


class GoPackage:
    def __init__(self, directory: Path) -> None:
        self._go = _go_command(
            missing=f"{directory} is a Go package and the go command is not installed"
        )
        self._directory = directory
        self._outputs = TemporaryDirectory(prefix="lazycloud-go-")

    def describe(self) -> tuple[AppFunctions, ...]:
        package = self._run("list", "-f", "{{.Name}}", ".").strip()
        if package != "main":
            raise ProgramError(
                f"{self._directory} holds the Go package {package}, not a main package",
                hint="Name a file of the program's main package, such as cmd/billing/main.go.",
            )
        system, architecture = self._run("env", "GOHOSTOS", "GOHOSTARCH").split()
        return describe_program(self._compile(system, architecture), program=self)

    def build(self, architecture: LinuxArchitecture) -> Mapping[str, Path]:
        return {PROGRAM_PATH: self._compile("linux", architecture.value)}

    def inputs(self, architecture: LinuxArchitecture) -> Collection[Path]:
        # A module of this workspace, and one a replace directive points at, is
        # source the user edits; any other version is fixed.
        listed = self._run(
            "list",
            "-e",
            "-deps",
            "-f",
            "{{with .Module}}{{if or .Main (and .Replace (not .Replace.Version))}}"
            "{{.GoMod}}\n{{$.Dir}}\n{{range $.EmbedFiles}}{{$.Dir}}/{{.}}\n{{end}}{{end}}{{end}}",
            ".",
            **_target("linux", architecture.value),
        ).splitlines()
        workspace = self._run("env", "GOWORK").strip()
        if workspace not in ("", "off"):
            listed.append(workspace)
        return {Path(line).resolve() for line in listed if line}

    def _compile(self, system: str, architecture: str) -> Path:
        output = Path(self._outputs.name) / f"{system}-{architecture}"
        self._run(
            "build",
            "-trimpath",
            "-buildvcs=false",
            "-ldflags=-s -w",
            "-o",
            str(output),
            ".",
            **_target(system, architecture),
        )
        output.chmod(0o755)
        return output

    def _run(self, *arguments: str, **variables: str) -> str:
        return _output([self._go, *arguments], cwd=self._directory, env={**os.environ, **variables})


def format_source(source: str) -> str:
    go = _go_command(missing="writing a Go package needs gofmt")
    gofmt = Path(_output([go, "env", "GOROOT"]).strip()) / "bin" / "gofmt"
    if not gofmt.is_file():
        raise ProgramError("the Go installation has no gofmt", hint=_INSTALL_GO)
    return _output([str(gofmt)], given=source)


def _go_command(*, missing: str) -> str:
    go = shutil.which("go")
    if go is None:
        raise ProgramError(missing, hint=_INSTALL_GO)
    return go


def _target(system: str, architecture: str) -> dict[str, str]:
    return {"CGO_ENABLED": "0", "GOOS": system, "GOARCH": architecture}


def _output(
    command: Sequence[str],
    *,
    cwd: Path | None = None,
    env: Mapping[str, str] | None = None,
    given: str = "",
) -> str:
    finished = subprocess.run(
        command,
        cwd=cwd,
        env=env,
        input=given,
        capture_output=True,
        encoding="utf-8",
        errors="replace",
        check=False,
    )
    if finished.returncode != 0:
        said = finished.stderr.strip()
        needs_cgo = "cgo" in said or "build constraints exclude all Go files" in said
        name = " ".join([Path(command[0]).name, *command[1:2]])
        raise ProgramError(
            said or f"{name} exited with {finished.returncode}",
            hint="Programs are built with CGO_ENABLED=0." if needs_cgo else "",
        )
    return finished.stdout


def load_package(directory: Path, *, terminal: Terminal) -> tuple[AppFunctions, ...]:
    """Build the Go package in `directory` and take the apps it passes to lazycloud.Main."""
    package = GoPackage(directory.resolve())
    with terminal.step("Program", f"building {directory}") as step:
        apps = package.describe()
        step.done(str(directory))
    return apps


__all__ = ["GoPackage", "format_source", "load_package"]
