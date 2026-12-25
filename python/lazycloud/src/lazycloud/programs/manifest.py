"""Programs that describe their own apps, as contracts/app.yaml defines."""

from __future__ import annotations

import os
import subprocess
from dataclasses import dataclass, field
from pathlib import Path
from tempfile import TemporaryDirectory

from pydantic import ValidationError

from lazycloud._shared.deployments import DeploymentKind
from lazycloud.abstractions.database import DatabaseDeclaration
from lazycloud.abstractions.image import Image, ImageBuildResult
from lazycloud.contracts import app
from lazycloud.contracts.api import (
    ClientContract,
    CreateDatabaseCredentialRequest,
    CreateDatabaseRequest,
    ImageSpec,
    SourceRef,
    WorkloadSpec,
)
from lazycloud.exceptions import ProgramError
from lazycloud.programs import AppFunctions, BuiltProgram, WorkloadSource

DESCRIBE_VARIABLE = "LAZYCLOUD_DESCRIBE"
DESCRIBE_TIMEOUT_SECONDS = 60.0

_NO_SOURCE = "0" * 64


def describe_program(executable: Path, *, program: BuiltProgram) -> tuple[AppFunctions, ...]:
    """Run a program built for this machine and read the apps it defines."""
    with TemporaryDirectory(prefix="lazycloud-describe-") as private:
        written = Path(private) / "manifest.json"
        try:
            finished = subprocess.run(
                [executable],
                env={**os.environ, DESCRIBE_VARIABLE: str(written)},
                stdin=subprocess.DEVNULL,
                capture_output=True,
                encoding="utf-8",
                errors="replace",
                timeout=DESCRIBE_TIMEOUT_SECONDS,
                check=False,
            )
        except subprocess.TimeoutExpired as exc:
            raise ProgramError(
                f"the program described no apps within {DESCRIBE_TIMEOUT_SECONDS:g} seconds",
                hint="Its main function must hand its apps to the SDK before it does other work.",
            ) from exc
        if finished.returncode != 0:
            raise ProgramError(
                finished.stderr.strip()
                or f"the program exited with {finished.returncode} instead of describing its apps"
            )
        if not written.is_file():
            raise ProgramError(
                "the program ended without describing its apps",
                hint="Its main function must hand its apps to the SDK's Main.",
            )
        try:
            manifest = app.Manifest.model_validate_json(written.read_bytes())
            return tuple(
                AppFunctions(
                    each.name,
                    tuple(_workload(each.name, item, program) for item in each.workloads),
                )
                for each in manifest.apps
            )
        except ValidationError as exc:
            # The values stay out of the message: a manifest can hold credentials.
            problems = "; ".join(
                f"{'.'.join(str(part) for part in error['loc'])}: {error['msg']}"
                for error in exc.errors(include_input=False, include_context=False)
            )
            raise ProgramError(
                f"the program described its apps in a way this CLI cannot read: {problems}",
                hint="Use the same version of the CLI and of the SDK the program is built with.",
            ) from None


@dataclass(eq=False, slots=True)
class DescribedWorkload:
    """A workload from a program's manifest."""

    _app_slug: str
    image: Image
    _spec: WorkloadSpec = field(repr=False)
    _databases: tuple[DatabaseDeclaration, ...]
    _source: WorkloadSource

    @property
    def kind(self) -> DeploymentKind:
        return DeploymentKind(self._spec.kind.value)

    @property
    def resource_name(self) -> str:
        return self._spec.name

    @property
    def machine(self) -> str | None:
        return self._spec.placement.machine if self._spec.placement is not None else None

    def client_contract(self) -> ClientContract | None:
        return self._spec.client_contract

    def source(self, root: Path) -> WorkloadSource:
        del root
        return self._source

    def declared_databases(self) -> tuple[DatabaseDeclaration, ...]:
        return self._databases

    def workload_spec(self, *, source_sha256: str, image: ImageBuildResult) -> WorkloadSpec:
        return self._spec.model_copy(
            update={
                "source": SourceRef(sha256=source_sha256),
                "image": ImageSpec.model_validate(image.spec_fields()),
            }
        )


def _workload(app_name: str, declared: app.Workload, program: BuiltProgram) -> DescribedWorkload:
    spec = WorkloadSpec.model_validate(
        {**declared.spec, "source": {"sha256": _NO_SOURCE}, "image": {}}
    )
    return DescribedWorkload(
        app_name,
        Image.from_manifest(declared.image),
        spec,
        tuple(
            DatabaseDeclaration(
                CreateDatabaseRequest.model_validate(database.request),
                tuple(
                    CreateDatabaseCredentialRequest.model_validate(credential)
                    for credential in database.credentials or ()
                ),
            )
            for database in declared.databases or ()
        ),
        WorkloadSource(
            tree=declared.sync_source, program=program if spec.handler is not None else None
        ),
    )


__all__ = ["DescribedWorkload", "describe_program"]
