from __future__ import annotations

import errno
import math
import os
import stat
from collections.abc import Mapping
from dataclasses import dataclass
from pathlib import Path

from pydantic import (
    BaseModel,
    ConfigDict,
    Field,
    JsonValue,
    SecretStr,
    ValidationError,
    field_validator,
)
from pydantic_settings import BaseSettings, SettingsConfigDict

from lazycloud._shared.app_identity import ENV_PREFIX
from lazycloud._shared.durable_files import write_atomic
from lazycloud._shared.paths import state_home
from lazycloud.exceptions import ConfigurationError
from lazycloud.json_contracts import validate_json_object

DEFAULT_PROFILE = "default"

CONFIG_FILE_MODE = 0o600
CONFIG_DIRECTORY_MODE = 0o700

PACKAGED_DEFAULT_ENDPOINT = "https://lazycloud.dev"

# `open(O_NOFOLLOW)` on a symlink reports `ELOOP` on Linux and macOS and
# `EMLINK` on the BSDs; both mean the same refusal here.
_SYMLINK_REFUSAL_ERRNOS = frozenset({errno.ELOOP, errno.EMLINK})


DEFAULT_RETRY_DELAY_SECONDS = 0.5
MAX_RETRY_DELAY_SECONDS = 8.0
_BOOLEANS = {"1": True, "t": True, "true": True, "0": False, "f": False, "false": False}


class ConfigError(ConfigurationError):
    pass


class ClientProfile(BaseModel):
    model_config = ConfigDict(extra="ignore")

    name: str = DEFAULT_PROFILE
    endpoint: str = ""
    workspace: str = ""
    token: SecretStr = SecretStr("")
    tls: bool = False

    def resolved_endpoint(self) -> str:
        return self.endpoint.strip() or PACKAGED_DEFAULT_ENDPOINT


class ClientConfig(BaseModel):
    model_config = ConfigDict(extra="ignore")

    active_profile: str = DEFAULT_PROFILE
    profiles: dict[str, ClientProfile] = Field(
        default_factory=lambda: {DEFAULT_PROFILE: ClientProfile()}
    )


class ClientSettings(BaseSettings):
    model_config = SettingsConfigDict(
        env_prefix=f"{ENV_PREFIX}_",
        env_file=None,
        extra="ignore",
        validate_default=False,
    )

    home: Path = Field(default_factory=state_home)
    config: Path | None = None
    profile: str = ""
    endpoint: str = ""
    workspace: str = ""
    token: str = ""
    tls: bool | None = None
    retry_delay_seconds: float = DEFAULT_RETRY_DELAY_SECONDS

    @field_validator("tls", mode="before")
    @classmethod
    def tls_is_true_or_false(cls, value: str) -> bool | None:
        text = value.strip().lower()
        if text and text not in _BOOLEANS:
            raise ValueError(f"{ENV_PREFIX}_TLS must be true or false")
        return _BOOLEANS.get(text)

    @field_validator("retry_delay_seconds", mode="before")
    @classmethod
    def retry_delay_is_in_range(cls, value: str) -> float:
        try:
            seconds = float(value.strip() or DEFAULT_RETRY_DELAY_SECONDS)
        except ValueError:
            seconds = math.nan
        if not 0 <= seconds <= MAX_RETRY_DELAY_SECONDS:
            raise ValueError(
                f"{ENV_PREFIX}_RETRY_DELAY_SECONDS must be a number of seconds "
                f"from 0 to {MAX_RETRY_DELAY_SECONDS:g}"
            )
        return seconds

    @property
    def home_path(self) -> Path:
        return self.home.expanduser().resolve()

    @property
    def config_path(self) -> Path:
        if self.config is not None:
            configured = self.config.expanduser()
            return configured.parent.resolve() / configured.name
        return self.home_path / "config.yaml"


@dataclass(frozen=True, slots=True)
class _ConfigFileIdentity:
    device: int
    inode: int
    modified_ns: int
    size: int

    @classmethod
    def observed(cls, status: os.stat_result) -> _ConfigFileIdentity:
        return cls(
            device=status.st_dev,
            inode=status.st_ino,
            modified_ns=status.st_mtime_ns,
            size=status.st_size,
        )


def settings() -> ClientSettings:
    try:
        return ClientSettings()
    except ValidationError as exc:
        problems = [
            str(error.get("ctx", {}).get("error") or error["msg"])
            for error in exc.errors(include_input=False)
        ]
        raise ConfigError("; ".join(problems)) from None


def list_profiles() -> list[ClientProfile]:
    return list(_load_client_config().profiles.values())


def active_profile_name() -> str:
    configured = settings().profile.strip()
    if configured:
        return configured
    return _load_client_config().active_profile


def get_profile(name: str | None = None, *, apply_env: bool = True) -> ClientProfile:
    current = settings()
    config = _load_client_config(current)
    selected = name or current.profile.strip() or config.active_profile
    profile = config.profiles.get(selected)
    if profile is None:
        if selected == DEFAULT_PROFILE:
            profile = ClientProfile()
        else:
            msg = f"profile not found: {selected}"
            raise ConfigError(msg)
    if not apply_env:
        return profile
    return _apply_environment_overrides(profile, current)


def set_profile(
    profile: ClientProfile,
    *,
    activate: bool = True,
) -> ClientProfile:
    validated = ClientProfile.model_validate(dict(profile))
    config, observed = _read_client_config()
    config.profiles[validated.name] = validated
    if activate:
        config.active_profile = validated.name
    _write_config_document(_config_data(config), expected=observed)
    return validated


def activate_profile(name: str) -> ClientProfile:
    config, observed = _read_client_config()
    profile = config.profiles.get(name)
    if profile is None:
        msg = f"profile not found: {name}"
        raise ConfigError(msg)
    config.active_profile = profile.name
    _write_config_document(_config_data(config), expected=observed)
    return profile


def delete_profile(name: str) -> None:
    if name == DEFAULT_PROFILE:
        msg = "the default profile cannot be deleted"
        raise ValueError(msg)
    config, observed = _read_client_config()
    config.profiles.pop(name, None)
    if config.active_profile == name:
        config.active_profile = DEFAULT_PROFILE
    _write_config_document(_config_data(config), expected=observed)


def _load_client_config(current: ClientSettings | None = None) -> ClientConfig:
    return _read_client_config(current)[0]


def _read_client_config(
    current: ClientSettings | None = None,
) -> tuple[ClientConfig, _ConfigFileIdentity | None]:
    path = (current or settings()).config_path
    loaded, identity = _read_config_document(path)
    raw_profiles = loaded.get("profiles")
    if raw_profiles is None:
        raw_profiles = {}
    elif not isinstance(raw_profiles, dict):
        msg = "config profiles must be an object"
        raise ConfigError(msg)
    normalized_profiles: dict[str, ClientProfile] = {}
    for profile_name, raw_profile in raw_profiles.items():
        if not isinstance(raw_profile, dict):
            msg = f"profile config must be an object: {profile_name}"
            raise ConfigError(msg)
        normalized_profiles[str(profile_name)] = _validated_profile(str(profile_name), raw_profile)
    normalized_profiles.setdefault(DEFAULT_PROFILE, ClientProfile())
    return _validated_config(loaded, normalized_profiles), identity


def _read_config_document(
    path: Path,
) -> tuple[dict[str, JsonValue], _ConfigFileIdentity | None]:
    import yaml

    descriptor = _open_config_for_read(path)
    if descriptor is None:
        return {}, None
    try:
        status = os.fstat(descriptor)
        _require_private_regular_file(status, path)
        _restrict_to_owner(descriptor, status)
        identity = _ConfigFileIdentity.observed(status)
    except BaseException:
        os.close(descriptor)
        raise
    with os.fdopen(descriptor, encoding="utf-8") as handle:
        try:
            raw_loaded = yaml.safe_load(handle)
        except yaml.YAMLError:
            # Raised without the cause: PyYAML quotes the offending source line,
            # which for this file can be the token itself.
            msg = f"profile config is not valid YAML: {path}"
            raise ConfigError(msg) from None
    if raw_loaded is None:
        return {}, identity
    try:
        return validate_json_object(raw_loaded), identity
    except ValidationError:
        msg = f"config file must contain an object: {path}"
        raise ConfigError(msg) from None


def _open_config_for_read(path: Path) -> int | None:
    try:
        return os.open(path, os.O_RDONLY | os.O_NOFOLLOW)
    except FileNotFoundError:
        return None
    except OSError as exc:
        if exc.errno in _SYMLINK_REFUSAL_ERRNOS:
            msg = f"profile config is a symlink; refusing to read it: {path}"
            raise ConfigError(msg) from None
        raise


def _config_identity(path: Path) -> _ConfigFileIdentity | None:
    try:
        status = os.lstat(path)
    except FileNotFoundError:
        return None
    if stat.S_ISLNK(status.st_mode):
        msg = f"profile config is a symlink; refusing to replace it: {path}"
        raise ConfigError(msg)
    _require_private_regular_file(status, path)
    return _ConfigFileIdentity.observed(status)


def _require_private_regular_file(status: os.stat_result, path: Path) -> None:
    if not stat.S_ISREG(status.st_mode):
        msg = f"profile config is not a regular file: {path}"
        raise ConfigError(msg)
    if status.st_uid != os.getuid():
        msg = f"profile config is owned by another user: {path}"
        raise ConfigError(msg)


def _restrict_to_owner(descriptor: int, status: os.stat_result) -> None:
    if stat.S_IMODE(status.st_mode) != CONFIG_FILE_MODE:
        os.fchmod(descriptor, CONFIG_FILE_MODE)


def _write_config_document(
    data: dict[str, JsonValue],
    *,
    expected: _ConfigFileIdentity | None,
) -> None:
    import yaml

    path = settings().config_path
    _prepared_config_directory(path.parent)
    _refuse_if_changed_since_read(path, expected)
    write_atomic(path, yaml.safe_dump(data, sort_keys=True).encode("utf-8"), CONFIG_FILE_MODE)


def _refuse_if_changed_since_read(path: Path, expected: _ConfigFileIdentity | None) -> None:
    if _config_identity(path) != expected:
        msg = f"profile config changed on disk during the update; re-run the command: {path}"
        raise ConfigError(msg)


def _prepared_config_directory(directory: Path) -> None:
    try:
        status = directory.stat()
    except FileNotFoundError:
        directory.mkdir(parents=True, exist_ok=True)
        os.chmod(directory, CONFIG_DIRECTORY_MODE)
        status = directory.stat()
    if not stat.S_ISDIR(status.st_mode):
        msg = f"profile config directory is not a directory: {directory}"
        raise ConfigError(msg)
    if status.st_uid != os.getuid():
        msg = f"profile config directory is owned by another user: {directory}"
        raise ConfigError(msg)
    mode = stat.S_IMODE(status.st_mode)
    if mode & stat.S_IWOTH and not mode & stat.S_ISVTX:
        msg = f"profile config directory is writable by every user: {directory}"
        raise ConfigError(msg)


def _validated_profile(name: str, raw: Mapping[str, JsonValue]) -> ClientProfile:
    try:
        return ClientProfile.model_validate({**raw, "name": name})
    except ValidationError as exc:
        msg = f"profile config is invalid: {name} ({_rejected_fields(exc)})"
        raise ConfigError(msg) from None


def _validated_config(
    document: Mapping[str, JsonValue],
    profiles: dict[str, ClientProfile],
) -> ClientConfig:
    try:
        return ClientConfig.model_validate({**document, "profiles": profiles})
    except ValidationError as exc:
        msg = f"profile config is invalid: {_rejected_fields(exc)}"
        raise ConfigError(msg) from None


def _rejected_fields(exc: ValidationError) -> str:
    """Name the fields a validation rejected, never the values it saw.

    Pydantic embeds the offending input in its own message, and one of these
    fields is the bearer token, so the chained cause is dropped and only field
    names reach the user.
    """
    names = sorted({str(error["loc"][0]) for error in exc.errors() if error["loc"]})
    return ", ".join(names) or "unknown field"


def _config_data(config: ClientConfig) -> dict[str, JsonValue]:
    return validate_json_object(
        {
            "active_profile": config.active_profile,
            "profiles": {
                name: _stored_profile(profile) for name, profile in config.profiles.items()
            },
        }
    )


def _stored_profile(profile: ClientProfile) -> dict[str, JsonValue]:
    stored: dict[str, JsonValue] = profile.model_dump(mode="json", exclude={"name", "token"})
    stored["token"] = profile.token.get_secret_value()
    return stored


def _apply_environment_overrides(
    profile: ClientProfile, current_settings: ClientSettings
) -> ClientProfile:
    updates: dict[str, object] = {}
    if current_settings.endpoint.strip():
        updates["endpoint"] = current_settings.endpoint.strip()
    if current_settings.workspace.strip():
        updates["workspace"] = current_settings.workspace.strip()
    if current_settings.token.strip():
        updates["token"] = SecretStr(current_settings.token.strip())
    if current_settings.tls is not None:
        updates["tls"] = current_settings.tls
    if not updates:
        return profile
    return profile.model_copy(update=updates)


__all__ = [
    "CONFIG_DIRECTORY_MODE",
    "CONFIG_FILE_MODE",
    "DEFAULT_PROFILE",
    "PACKAGED_DEFAULT_ENDPOINT",
    "ClientConfig",
    "ClientProfile",
    "ClientSettings",
    "ConfigError",
    "activate_profile",
    "active_profile_name",
    "delete_profile",
    "get_profile",
    "list_profiles",
    "set_profile",
    "settings",
]
