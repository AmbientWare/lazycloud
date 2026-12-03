from __future__ import annotations

import pytest
from lazycloud.config import (
    PACKAGED_DEFAULT_ENDPOINT,
    ClientProfile,
    set_profile,
)
from lazycloud.control import control_workspace_scope, resolve_control_client_config
from pydantic import SecretStr


@pytest.mark.parametrize(
    ("source", "expected"),
    [
        ("profile", ("https://api.example", "profile-token", "profile-workspace")),
        ("explicit", ("https://api.example", "explicit-token", "explicit-workspace")),
        ("scope", ("https://api.example", "profile-token", "scoped-workspace")),
        ("packaged", (PACKAGED_DEFAULT_ENDPOINT, None, "")),
        ("environment", ("https://env.example", "env-token", "env-workspace")),
        ("bare-host", ("http://127.0.0.1:8080", None, "")),
    ],
)
def test_connection_settings_resolve_argument_then_scope_then_environment_then_profile(
    source: str,
    expected: tuple[str, str | None, str],
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.delenv("LAZYCLOUD_ENDPOINT", raising=False)
    if source in {"profile", "scope", "environment"}:
        set_profile(
            ClientProfile(
                name="company",
                endpoint="https://api.example",
                token=SecretStr("profile-token"),
                workspace="profile-workspace",
            )
        )
    if source == "environment":
        monkeypatch.setenv("LAZYCLOUD_ENDPOINT", "https://env.example")
        monkeypatch.setenv("LAZYCLOUD_TOKEN", "env-token")
        monkeypatch.setenv("LAZYCLOUD_WORKSPACE", "env-workspace")
    elif source == "bare-host":
        monkeypatch.setenv("LAZYCLOUD_ENDPOINT", "127.0.0.1:8080")

    if source == "explicit":
        config = resolve_control_client_config(
            endpoint="https://api.example",
            token="explicit-token",
            workspace="explicit-workspace",
        )
    elif source == "scope":
        with control_workspace_scope("scoped-workspace"):
            config = resolve_control_client_config()
    else:
        config = resolve_control_client_config()

    assert (config.endpoint, config.token, config.workspace) == expected
