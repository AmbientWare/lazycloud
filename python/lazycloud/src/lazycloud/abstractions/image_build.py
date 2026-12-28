from __future__ import annotations

import re
from dataclasses import dataclass, field
from types import TracebackType
from typing import Self
from uuid import UUID

from lazycloud.abstractions.image import Image, ImageVerification
from lazycloud.clients.api import ApiClient
from lazycloud.contracts.api import (
    ErrorCode,
    ImageBuild,
    ImageBuildLogEntry,
    ImageBuildPhase,
    ImageBuildStatus,
    ImageDefinition,
)
from lazycloud.exceptions import ApiError, ImageBuildError
from lazycloud.results import ImageInfo
from lazycloud.session.logs import resumed_stream
from lazycloud.session.task import retry_transient
from lazycloud.terminal import Terminal, TerminalStep

_BUILD_WAIT_SECONDS = 30
_MAX_BUILD_ATTEMPTS = 2
_DEFINITION_ERRORS = frozenset({ErrorCode.invalid_request, ErrorCode.unsupported})
_PHASE_SUMMARIES = {
    ImageBuildPhase.queued: "queued",
    ImageBuildPhase.starting: "starting build container",
    ImageBuildPhase.building: "building",
    ImageBuildPhase.finished: "finishing",
}
_WAITING_SUMMARIES = frozenset(
    {_PHASE_SUMMARIES[ImageBuildPhase.queued], _PHASE_SUMMARIES[ImageBuildPhase.starting]}
)


@dataclass(frozen=True)
class ResolvedImage:
    """The platform's answer about an image, and the definition it asks to build."""

    verification: ImageVerification
    image: ImageInfo | None = None
    definition: ImageDefinition | None = None


@dataclass(slots=True)
class ImageBuildOperation:
    image: Image
    client: ApiClient
    workspace: str
    terminal: Terminal | None = None
    _step: TerminalStep | None = field(default=None, init=False, repr=False)
    _resolved: ResolvedImage | None = field(default=None, init=False, repr=False)
    _stage: str = field(default="", init=False)
    _attempt: int = field(default=1, init=False)

    def __enter__(self) -> Self:
        terminal = self.terminal or Terminal(quiet=True)
        self._step = terminal.step("Image", "preparing")
        self._step.__enter__()
        return self

    def __exit__(
        self,
        exc_type: type[BaseException] | None,
        exc: BaseException | None,
        traceback: TracebackType | None,
    ) -> None:
        if self._step is not None:
            self._step.__exit__(exc_type, exc, traceback)

    @property
    def step(self) -> TerminalStep:
        if self._step is None:
            raise RuntimeError("an image build operation runs inside a with block")
        return self._step

    def verify(self) -> None:
        resolved = resolve_image(self.image, self.client, self.workspace)
        self._resolved = resolved
        if not resolved.verification.valid:
            raise self._failed(resolved.verification.reason, image_id=self.image._id or "")
        if resolved.image is not None and resolved.image.ready:
            self.step.done(f"{_runtime_label(resolved.image)}cached")

    def finish(self) -> ImageInfo:
        if self._resolved is None:
            raise RuntimeError("an image is verified before it is built")
        known, definition = self._resolved.image, self._resolved.definition
        if known is not None and known.ready:
            return known
        try:
            if definition is not None:
                resolution = self.client.build_image(self.workspace, definition)
            else:
                assert self.image._id is not None
                resolution = self.client.prepare_image(self.workspace, self.image._id)
        except ApiError as exc:
            if exc.code not in _DEFINITION_ERRORS and exc.code is not ErrorCode.conflict:
                raise
            raise self._failed(exc.message, image_id=self.image._id or "") from exc
        image = resolution.image
        if resolution.build is None:
            if not image.ready:
                raise self._failed("the platform started no build", image_id=image.id)
            self.step.done(f"{_runtime_label(image)}cached")
            return image
        build = self._follow(resolution.build)
        if build.status is not ImageBuildStatus.succeeded:
            raise self._failed(
                build.failure or "the build failed", image_id=image.id, build_id=str(build.id)
            )
        self.step.done(f"{_runtime_label(image)}built")
        return image.model_copy(update={"ready": True, "ready_at": build.finished_at})

    def _failed(self, reason: str, *, image_id: str, build_id: str = "") -> ImageBuildError:
        self.step.fail("failed")
        if build_id and self.step.terminal.enabled:
            # The step printed the rest of a build's log.
            reason = reason.partition("\n")[0]
        return ImageBuildError(reason, image_id=image_id, build_id=build_id)

    def _follow(self, build: ImageBuild) -> ImageBuild:
        self._show_build(build)
        build_id = build.id
        cursor = 0
        while True:
            cursor = self._follow_logs(build_id, cursor)
            build = retry_transient(
                lambda: self.client.get_image_build(
                    self.workspace, build_id, wait_seconds=_BUILD_WAIT_SECONDS
                )
            )
            if build.status is not ImageBuildStatus.building:
                return build
            self._show_build(build)

    def _follow_logs(self, build_id: UUID, cursor: int) -> int:
        for entry in resumed_stream(
            lambda after, tail: self.client.stream_image_build_logs(
                self.workspace, build_id, after=after, follow=True
            ),
            after=cursor,
        ):
            cursor = entry.id
            self._show_log(entry)
        return cursor

    def _show_build(self, build: ImageBuild) -> None:
        if (
            not self._stage
            or build.attempt != self._attempt
            or build.phase is not ImageBuildPhase.building
        ):
            self._stage = _PHASE_SUMMARIES[build.phase]
        self._attempt = build.attempt
        self.step.update(_attempt_summary(self._stage, self._attempt))

    def _show_log(self, entry: ImageBuildLogEntry) -> None:
        self.step.log(entry.data)
        if entry.attempt != self._attempt or self._stage in _WAITING_SUMMARIES:
            self._attempt = entry.attempt
            self._stage = _PHASE_SUMMARIES[ImageBuildPhase.building]
        self._stage = _build_summary(entry.data, self._stage)
        self.step.update(_attempt_summary(self._stage, self._attempt))


def resolve_image(image: Image, client: ApiClient, workspace: str) -> ResolvedImage:
    """Ask the platform about an image, after uploading its build context."""
    if image._id is not None:
        return _resolve_id(client, workspace, image._id)
    definition = image._uploaded_definition(client, workspace)
    try:
        resolution = client.resolve_image(workspace, definition)
    except ApiError as exc:
        if exc.code not in _DEFINITION_ERRORS:
            raise
        return ResolvedImage(ImageVerification("", False, False, exc.message))
    known = resolution.image
    build_id = str(resolution.build.id) if resolution.build is not None else ""
    return ResolvedImage(
        ImageVerification(known.id, True, known.ready, build_id=build_id), known, definition
    )


def _resolve_id(client: ApiClient, workspace: str, image_id: str) -> ResolvedImage:
    try:
        known = client.get_image(workspace, image_id)
    except ApiError as exc:
        if exc.code is not ErrorCode.not_found and exc.code not in _DEFINITION_ERRORS:
            raise
        return ResolvedImage(ImageVerification(image_id, False, False, exc.message))
    return ResolvedImage(ImageVerification(known.id, True, known.ready), known)


def _runtime_label(image: ImageInfo) -> str:
    return f"python {image.python_version} · " if image.python_version else ""


def _attempt_summary(summary: str, attempt: int) -> str:
    if attempt > 1:
        return f"retry {attempt}/{_MAX_BUILD_ATTEMPTS} · {summary}"
    return summary


_BUILDKIT_STEP = re.compile(r"^#\d+ \[(?:\S+ )?(\d+)/(\d+)\] (.*)$")


def _build_summary(line: str, current: str) -> str:
    matched = _BUILDKIT_STEP.match(line.strip())
    if matched is None:
        return current
    instruction = matched.group(3).split("@", 1)[0]
    return f"step {matched.group(1)}/{matched.group(2)} · {instruction[:48]}"


__all__ = ["ImageBuildOperation", "ResolvedImage", "resolve_image"]
