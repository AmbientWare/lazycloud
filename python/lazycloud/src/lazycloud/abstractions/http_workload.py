from __future__ import annotations

from dataclasses import dataclass
from typing import TYPE_CHECKING, Any, ClassVar, TypeVar

from lazycloud.abstractions.deployable import Previewable
from lazycloud.abstractions.metadata import HandlerDefinition, HandlerOptions

if TYPE_CHECKING:
    from lazycloud.abstractions.image import BuiltImage
    from lazycloud.contracts.api import WorkloadSpec


@dataclass(kw_only=True, eq=False)
class HttpOptions(Previewable, HandlerOptions):
    """The options of what answers HTTP requests."""

    domain: str | None = None
    workers: int | None = None
    checkpoint: bool = False


HttpOptionsT = TypeVar("HttpOptionsT", bound=HttpOptions)


class HttpDefinition(HandlerDefinition[HttpOptionsT]):
    http_kind: ClassVar[str]

    def workload_spec(self, *, source_sha256: str, image: BuiltImage) -> WorkloadSpec:
        return self._http_spec(source_sha256=source_sha256, image=image)

    def _http_spec(
        self,
        *,
        source_sha256: str,
        image: BuiltImage,
        http: dict[str, Any] | None = None,
        **own: Any,
    ) -> WorkloadSpec:
        options = self.options
        fields: dict[str, Any] = {
            "kind": self.http_kind,
            "workers": options.workers,
            "domain": options.domain.strip().rstrip(".").lower() if options.domain else None,
            **(http or {}),
        }
        return self._handler_spec(
            source_sha256=source_sha256,
            image=image,
            http={name: value for name, value in fields.items() if value is not None},
            checkpoint={} if options.checkpoint else None,
            **own,
        )


__all__ = ["HttpDefinition", "HttpOptions"]
