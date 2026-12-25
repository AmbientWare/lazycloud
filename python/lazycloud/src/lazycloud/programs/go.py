from __future__ import annotations

import os
import shutil
import subprocess
from collections.abc import Collection, Mapping
from pathlib import Path
from tempfile import TemporaryDirectory
from typing import TYPE_CHECKING

from lazycloud.exceptions import ProgramError
from lazycloud.programs import AppFunctions, Selection, WorkloadDefinition
from lazycloud.programs.manifest import describe_program

if TYPE_CHECKING:
    from lazycloud._shared.image_building.authoring import LinuxArchitecture
    from lazycloud.terminal import Terminal

PROGRAM_PATH = ".lazycloud/app"
INSTALL_GO = "Install Go from https://go.dev/dl and make sure go is on your PATH."


class GoPackage:
    def __init__(self, directory: Path) -> None:
        go = shutil.which("go")
        if go is None:
            raise ProgramError(
                f"{directory} is a Go package and the go command is not installed",
                hint=INSTALL_GO,
            )
        self._go = go
        self._directory = directory
        self._outputs = TemporaryDirectory(prefix="lazycloud-go-")

    def describe(self) -> tuple[AppFunctions, ...]:
        package = self._run("list", "-f", "{{.Name}}", ".").strip()
        if package != "main":
            raise ProgramError(
                f"{self._directory} holds the Go package {package}, not a main package",
                hint="Name the directory of the program's main package, such as ./cmd/billing.",
            )
        system, architecture = self._run("env", "GOHOSTOS", "GOHOSTARCH").split()
        return describe_program(self._compile(system, architecture), program=self)

    def build(self, architecture: LinuxArchitecture) -> Mapping[str, Path]:
        return {PROGRAM_PATH: self._compile("linux", architecture.value)}

    def inputs(self) -> Collection[Path]:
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
            CGO_ENABLED="0",
            GOOS=system,
            GOARCH=architecture,
        )
        output.chmod(0o755)
        return output

    def _run(self, *arguments: str, **variables: str) -> str:
        finished = subprocess.run(
            [self._go, *arguments],
            cwd=self._directory,
            env={**os.environ, **variables},
            stdin=subprocess.DEVNULL,
            capture_output=True,
            encoding="utf-8",
            errors="replace",
            check=False,
        )
        if finished.returncode != 0:
            raise ProgramError(
                finished.stderr.strip() or f"go {arguments[0]} exited with {finished.returncode}"
            )
        return finished.stdout


def load_package(directory: Path, name: str, *, reference: str, terminal: Terminal) -> Selection:
    """Build the Go package in `directory` and take what `name` names of it.

    That is every app without a name, one app as `app.*`, and one workload by
    its name or, where several share it, as `app.kind.name`.
    """
    package = GoPackage(directory.resolve())
    with terminal.step("Program", f"building {directory}") as step:
        apps = package.describe()
        step.done(str(directory))
    if not name:
        return Selection(reference, apps=apps)
    if name.endswith(".*"):
        chosen = tuple(app for app in apps if name == f"{app.app}.*")
        if not chosen:
            raise ProgramError(
                f"{directory} defines no app named {name.removesuffix('.*')!r}",
                hint=f"It defines {', '.join(app.app for app in apps) or 'none'}.",
            )
        return Selection(reference, apps=chosen)
    workloads = [workload for app in apps for workload in app.functions]
    named = [item for item in workloads if name in (item.resource_name, _full_name(item))]
    if len(named) == 1:
        return Selection(reference, workload=named[0])
    if named:
        raise ProgramError(
            f"{reference} names several workloads",
            hint="Name one of: "
            + ", ".join(f"{directory}:{_full_name(item)}" for item in named)
            + ".",
        )
    raise ProgramError(
        f"{directory} defines no workload named {name!r}",
        hint="It defines "
        + (", ".join(f"{directory}:{item.resource_name}" for item in workloads) or "none")
        + ".",
    )


def _full_name(workload: WorkloadDefinition) -> str:
    return f"{workload._app_slug}.{workload.kind.value}.{workload.resource_name}"


__all__ = ["INSTALL_GO", "GoPackage", "load_package"]
