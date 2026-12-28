from __future__ import annotations

import math
import re
from collections.abc import Callable, Iterable, Mapping
from dataclasses import dataclass, field
from enum import Enum
from operator import index
from pathlib import Path
from typing import (
    TYPE_CHECKING,
    Any,
    ClassVar,
    Generic,
    Protocol,
    SupportsFloat,
    SupportsIndex,
    TypeVar,
    runtime_checkable,
)

from pydantic import JsonValue, ValidationError

from lazycloud._shared.callables import undecorated
from lazycloud._shared.callbacks import normalize_callback_url
from lazycloud._shared.deployment_records import DEFAULT_CPU, DEFAULT_MEMORY
from lazycloud._shared.deployments import workload_label
from lazycloud._shared.gpu import GpuInput, gpu_preference
from lazycloud._shared.lifecycle import LifecycleHookName
from lazycloud._shared.resources import parse_mebibytes
from lazycloud.abstractions.database import (
    DatabaseDeclaration,
    DatabaseUse,
    declared_databases,
    workload_secrets,
)
from lazycloud.abstractions.image import BuiltImage, Image
from lazycloud.abstractions.options import RETRY_KINDS, Autoscaler, RetryPolicy
from lazycloud.abstractions.volume import CloudBucket, Volume, VolumeMount, volume_mounts
from lazycloud.control import ApiConnection
from lazycloud.exceptions import ProgramError
from lazycloud.programs import WorkloadSource, located
from lazycloud.references import (
    calling_line,
    dotted_reference,
    import_folders,
    module_source,
    refuse_unimportable,
)

if TYPE_CHECKING:
    from lazycloud._shared.deployments import DeploymentKind
    from lazycloud.contracts.api import ClientContract, WorkloadSpec


@runtime_checkable
class DictExportable(Protocol):
    def to_dict(self) -> Mapping[str, JsonValue]: ...


@runtime_checkable
class ModelDumpable(Protocol):
    def model_dump(self, *, mode: str) -> Mapping[str, JsonValue]: ...


HookReference = str | Callable[..., Any]
HookInput = HookReference | Iterable[HookReference]
SchemaInput = Mapping[str, JsonValue] | DictExportable | ModelDumpable | None

_NAME = re.compile(r"[A-Za-z_][A-Za-z0-9_-]{0,62}", re.ASCII)
REGIONS = ("us-east", "us-west", "eu-central", "eu-north", "ap-southeast")


@dataclass(kw_only=True, eq=False)
class WorkloadOptions:
    _app: str = field(repr=False)
    _workspace: str | None = field(default=None, repr=False)
    _connection: ApiConnection = field(default_factory=ApiConnection, init=False, repr=False)
    name: str
    image: Image = field(default_factory=Image)
    cpu: float = DEFAULT_CPU
    cpu_limit: float | None = None
    memory: str = DEFAULT_MEMORY
    memory_limit: str | None = None
    disk: str | None = None
    gpu: GpuInput = None
    gpu_count: int = 0
    env: Mapping[str, str] = field(default_factory=dict[str, str])
    secrets: Iterable[str] = ()
    volumes: Iterable[Volume | CloudBucket] = ()
    databases: Iterable[DatabaseUse] = ()
    docker: bool = False
    preemptible: bool = True
    region: str | None = None
    availability_zone: str | None = None
    machine: str | None = None
    metadata: Mapping[str, Any] = field(default_factory=dict[str, Any])
    _defined_at: str = field(default_factory=calling_line, init=False, repr=False)

    def __post_init__(self) -> None:
        if not _NAME.fullmatch(self.name):
            raise ValueError(
                f"{self.name!r} is not a name: use letters, digits, underscores and hyphens, "
                "start with a letter or underscore, and stay within 63 characters"
            )
        self.env = dict(self.env)
        self.databases = tuple(self.databases)
        self.secrets = tuple(workload_secrets(self.secrets, self.databases))
        self.volumes = tuple(self.volumes)
        self.metadata = dict(self.metadata)
        volume_mounts(self.volumes)
        self._resources()
        if (self.region or self.availability_zone) and self.machine:
            raise ValueError(
                "region or availability zone and a named machine cannot be selected together"
            )
        if self.region is not None and self.region not in REGIONS:
            raise ValueError(f"region {self.region!r} is not one of {', '.join(REGIONS)}")

    def _resources(self) -> dict[str, Any]:
        if _whole("gpu_count", self.gpu_count) < 0:
            raise ValueError("gpu_count cannot be negative")
        resources: dict[str, Any] = {
            "cpu_millis": _millis("cpu", self.cpu),
            "memory_mib": _mebibytes("memory", self.memory),
        }
        if self.cpu_limit is not None:
            resources["cpu_limit_millis"] = _millis("cpu_limit", self.cpu_limit)
        if self.memory_limit is not None:
            resources["memory_limit_mib"] = _mebibytes("memory_limit", self.memory_limit)
        if self.disk is not None:
            resources["disk_mib"] = _mebibytes("disk", self.disk)
        if gpu := gpu_preference(self.gpu):
            resources["gpu"] = list(gpu)
        if self.gpu_count:
            resources["gpu_count"] = self.gpu_count
        return resources


@dataclass(kw_only=True, eq=False)
class HandlerOptions(WorkloadOptions):
    timeout: int | None = None
    concurrency: int | None = None
    keep_warm: int | None = None
    max_pending_tasks: int | None = None
    autoscaler: Autoscaler | None = None
    callback_url: str | None = None
    authorized: bool = True
    on_start: HookInput = ()
    on_stop: HookInput = ()

    def __post_init__(self) -> None:
        super().__post_init__()
        self.callback_url = normalize_callback_url(self.callback_url)
        for name in LifecycleHookName:
            hooks = _hooks(getattr(self, name.value, ()))
            for hook in hooks:
                if not isinstance(hook, str):
                    refuse_unimportable(undecorated(hook))
            if hooks:
                setattr(self, name.value, hooks)


OptionsT = TypeVar("OptionsT", bound=WorkloadOptions)
HandlerOptionsT = TypeVar("HandlerOptionsT", bound=HandlerOptions)


class OptionsDefinition(Generic[OptionsT]):
    kind: ClassVar[DeploymentKind]

    def __init__(self, options: OptionsT) -> None:
        self.options = options

    @property
    def app(self) -> str:
        return self.options._app

    @property
    def workspace(self) -> str | None:
        return self.options._workspace

    @property
    def resource_name(self) -> str:
        return self.options.name

    @property
    def label(self) -> str:
        return workload_label(self.kind.value, self.resource_name)

    @property
    def defined_at(self) -> str:
        return self.options._defined_at

    @property
    def image(self) -> Image:
        return self.options.image

    @property
    def machine(self) -> str | None:
        return self.options.machine

    def client_contract(self) -> ClientContract | None:
        return None

    def source(self, root: Path) -> WorkloadSource:
        del root
        return WorkloadSource()

    def declared_databases(self) -> list[DatabaseDeclaration]:
        return declared_databases(self.options.databases)

    def _spec(self, *, source_sha256: str, image: BuiltImage, **own: Any) -> WorkloadSpec:
        from lazycloud._shared.options import option_problems
        from lazycloud.contracts.api import WorkloadSpec

        options = self.options
        placement: dict[str, Any] = {
            "machine": options.machine,
            "region": options.region,
            "availability_zone": options.availability_zone,
            "preemptible": None if options.preemptible else False,
        }
        fields: dict[str, Any] = {
            "environment": options.env,
            "metadata": options.metadata,
            "secrets": options.secrets,
            "volumes": [_volume_spec(mount) for mount in volume_mounts(options.volumes)],
            "docker_enabled": options.docker or None,
            "placement": {name: value for name, value in placement.items() if value is not None},
        }
        spec: dict[str, Any] = {
            "kind": self.kind,
            "name": self.resource_name,
            "source": {"sha256": source_sha256},
            "image": image.spec_fields(),
            "resources": options._resources(),
        }
        spec |= {name: value for name, value in fields.items() if value}
        spec |= {name: value for name, value in own.items() if value is not None}
        try:
            return WorkloadSpec.model_validate(spec)
        except ValidationError as exc:
            problem = f"{self.label} has invalid options: {option_problems(exc)}"
            raise ProgramError(located(self.defined_at, problem)) from exc


class HandlerDefinition(OptionsDefinition[HandlerOptionsT]):
    def __init__(self, options: HandlerOptionsT, func: Callable[..., Any]) -> None:
        super().__init__(options)
        refuse_unimportable(func)
        self._func = func

    @property
    def _reference(self) -> str:
        return dotted_reference(self._func)

    def source(self, root: Path) -> WorkloadSource:
        return module_source(self._reference, root)

    def _handler_spec(self, *, source_sha256: str, image: BuiltImage, **own: Any) -> WorkloadSpec:
        options = self.options
        contract = self.client_contract()
        fields: dict[str, Any] = {
            "environment": _with_import_folders(options.env),
            "runtime": "python",
            "handler": self._reference,
            "timeout_seconds": options.timeout,
            "concurrency": options.concurrency,
            "keep_warm_seconds": options.keep_warm,
            "max_pending_tasks": options.max_pending_tasks,
            "autoscaler": (
                options.autoscaler.model_dump(exclude_unset=True) if options.autoscaler else None
            ),
            "callback_url": options.callback_url,
            "authorized": None if options.authorized else False,
            "lifecycle_hooks": _lifecycle_hooks(options),
            "client_contract": (
                contract.model_dump(mode="json", exclude_unset=True) if contract else None
            ),
        }
        return self._spec(source_sha256=source_sha256, image=image, **fields, **own)


def _with_import_folders(environment: Mapping[str, str]) -> dict[str, str] | None:
    folders = [f"/workspace/{folder.as_posix()}" for folder in import_folders()]
    if not folders:
        return None
    own = environment.get("PYTHONPATH")
    return {**environment, "PYTHONPATH": ":".join([own, *folders] if own else folders)}


def _volume_spec(mount: VolumeMount) -> dict[str, Any]:
    spec: dict[str, Any] = {
        "name": mount.name,
        "mount_path": mount.mount_path,
        "read_only": mount.read_only,
    }
    if mount.cloud_bucket is not None:
        spec["cloud_bucket"] = mount.cloud_bucket
    return spec


def _whole(option: str, value: object) -> int:
    if not isinstance(value, SupportsIndex):
        raise ValueError(f"{option}: {value!r} is not a whole number")
    return index(value)


def _number(option: str, value: object) -> float:
    if not isinstance(value, SupportsFloat):
        raise ValueError(f"{option}: {value!r} is not a number")
    return float(value)


def _mebibytes(option: str, size: object) -> int:
    if not isinstance(size, str):
        raise ValueError(f"{option}: {size!r} is not a size such as 512Mi or 4Gi")
    try:
        return parse_mebibytes(size)
    except ValueError as exc:
        raise ValueError(f"{option}: {exc}") from None


def _millis(option: str, given: object) -> int:
    cores = _number(option, given)
    if not (math.isfinite(cores) and cores > 0):
        raise ValueError(f"{option}: {cores!r} is not a positive number of cores")
    return round(cores * 1000)


def _lifecycle_hooks(options: HandlerOptions) -> dict[str, list[str]] | None:
    hooks = {
        name.value: [_hook_reference(hook) for hook in _hooks(getattr(options, name.value, ()))]
        for name in LifecycleHookName
    }
    return {name: references for name, references in hooks.items() if references} or None


def _hooks(value: HookInput) -> tuple[HookReference, ...]:
    hooks = (value,) if isinstance(value, str) or callable(value) else tuple(value)
    for hook in hooks:
        if not isinstance(hook, str) and not callable(hook):
            raise TypeError(f"a hook is a function or a reference to one, not {hook!r}")
    return tuple(hook for hook in hooks if hook != "")


def _hook_reference(hook: HookReference) -> str:
    return hook if isinstance(hook, str) else dotted_reference(undecorated(hook))


def schema_metadata(value: SchemaInput) -> dict[str, JsonValue]:
    if value is None:
        return {}
    if isinstance(value, DictExportable):
        raw = value.to_dict()
    elif isinstance(value, ModelDumpable):
        raw = value.model_dump(mode="json")
    else:
        raw = value
    return _json_object(raw, field="schema")


def retry_policy_config(
    policy: RetryPolicy | None,
    *,
    retries: int | None,
    retry_delay: float | None,
    default_retries: int,
) -> RetryPolicy:
    if retries is not None:
        retries = _whole("retries", retries)
    if retry_delay is not None:
        retry_delay = _number("retry_delay", retry_delay)
    if (retries or 0) < 0 or (retry_delay or 0) < 0:
        raise ValueError("retries and retry_delay cannot be negative")
    fields = policy.model_dump(exclude_unset=True) if policy is not None else {}
    if retries is not None:
        fields["max_attempts"] = retries + 1
    elif fields.get("max_attempts") is None:
        fields["max_attempts"] = default_retries + 1
    if retry_delay is not None:
        fields["delay"] = retry_delay
    return RetryPolicy(**fields)


def retry_policy_spec(policy: RetryPolicy) -> dict[str, Any]:
    given = policy.model_dump(mode="json", exclude_none=True, exclude_unset=True)
    spec = {
        name: given[option]
        for name, option in (
            ("max_attempts", "max_attempts"),
            ("delay_seconds", "delay"),
            ("backoff", "backoff"),
            ("max_delay_seconds", "max_delay"),
        )
        if option in given
    }
    kinds = list(dict.fromkeys(policy.retry_on))
    if set(kinds) != set(RETRY_KINDS):
        spec["retry_on"] = kinds
    return spec


def _json_object(value: Mapping[str, JsonValue], *, field: str) -> dict[str, JsonValue]:
    result: dict[str, JsonValue] = {}
    for key, item in value.items():
        if not isinstance(key, str):
            msg = f"{field} keys must be strings"
            raise TypeError(msg)
        result[key] = _json_value(item, field=field)
    return result


def _json_value(value: JsonValue, *, field: str) -> JsonValue:
    if value is None or isinstance(value, str | int | float | bool):
        return value
    if isinstance(value, Mapping):
        return _json_object(value, field=field)
    if isinstance(value, list | tuple | set):
        return [_json_value(item, field=field) for item in value]
    if isinstance(value, Enum) and isinstance(value.value, str | int | float):
        return value.value
    msg = f"{field} value is not JSON serializable: {value!r}"
    raise TypeError(msg)


__all__ = [
    "REGIONS",
    "HandlerDefinition",
    "HandlerOptions",
    "HookInput",
    "OptionsDefinition",
    "SchemaInput",
    "WorkloadOptions",
    "retry_policy_config",
    "retry_policy_spec",
    "schema_metadata",
]
