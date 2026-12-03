from __future__ import annotations

import json
import stat
from pathlib import Path

import pytest
from lazycloud.cli.main import start as client_start
from lazycloud.config import (
    CONFIG_DIRECTORY_MODE,
    DEFAULT_PROFILE,
    PACKAGED_DEFAULT_ENDPOINT,
    ClientProfile,
    ConfigError,
    activate_profile,
    active_profile_name,
    delete_profile,
    get_profile,
    list_profiles,
    set_profile,
    settings,
)
from pydantic import SecretStr

from tests.cli import invoke_cli


def test_sdk_profile_lifecycle_uses_sdk_config_owner(
    monkeypatch: pytest.MonkeyPatch,
    tmp_path: Path,
) -> None:
    monkeypatch.delenv("LAZYCLOUD_ENDPOINT", raising=False)
    monkeypatch.chdir(tmp_path)

    assert get_profile().name == DEFAULT_PROFILE
    assert get_profile().endpoint == ""
    assert get_profile().resolved_endpoint() == PACKAGED_DEFAULT_ENDPOINT

    saved = set_profile(
        ClientProfile(
            name="company",
            endpoint="https://api.example",
            workspace="platform",
            token=SecretStr("token"),
            tls=True,
        )
    )

    assert saved.name == "company"
    assert active_profile_name() == "company"
    assert get_profile().endpoint == "https://api.example"
    assert get_profile().resolved_endpoint() == "https://api.example"
    assert get_profile().workspace == "platform"
    assert {item.name for item in list_profiles()} == {DEFAULT_PROFILE, "company"}

    activate_profile(DEFAULT_PROFILE)
    assert active_profile_name() == DEFAULT_PROFILE

    delete_profile("company")
    with pytest.raises(KeyError, match="profile not found"):
        get_profile("company")


def test_sdk_profile_environment_overrides(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setenv("LAZYCLOUD_ENDPOINT", "https://env.example")
    monkeypatch.setenv("LAZYCLOUD_WORKSPACE", "env-workspace")
    monkeypatch.setenv("LAZYCLOUD_TOKEN", "env-token")
    monkeypatch.setenv("LAZYCLOUD_TLS", "true")

    profile = get_profile()

    assert profile.endpoint == "https://env.example"
    assert profile.workspace == "env-workspace"
    assert profile.token.get_secret_value() == "env-token"
    assert profile.tls is True


def test_sdk_profile_file_stays_owner_only_across_creation_and_update(
    monkeypatch: pytest.MonkeyPatch,
    tmp_path: Path,
) -> None:
    monkeypatch.setenv("LAZYCLOUD_HOME", str(tmp_path / "state"))

    set_profile(
        ClientProfile(name="company", endpoint="https://api.example", token=SecretStr("stored"))
    )
    path = settings().config_path

    assert stat.S_IMODE(path.parent.stat().st_mode) == 0o700
    assert stat.S_IMODE(path.stat().st_mode) == 0o600

    path.chmod(0o644)
    set_profile(
        ClientProfile(name="other", endpoint="https://other.example", token=SecretStr("stored"))
    )

    assert stat.S_IMODE(path.stat().st_mode) == 0o600


def test_sdk_profile_write_refuses_a_symlink_or_non_regular_config_path(
    monkeypatch: pytest.MonkeyPatch,
    tmp_path: Path,
) -> None:
    monkeypatch.setenv("LAZYCLOUD_HOME", str(tmp_path / "state"))

    set_profile(
        ClientProfile(name="company", endpoint="https://api.example", token=SecretStr("stored"))
    )
    path = settings().config_path
    planted = tmp_path / "planted.yaml"
    planted.write_text("profiles: {}\n", encoding="utf-8")
    path.unlink()
    path.symlink_to(planted)

    with pytest.raises(ConfigError, match="symlink"):
        set_profile(
            ClientProfile(
                name="company", endpoint="https://api.example", token=SecretStr("rotated")
            )
        )

    assert planted.read_text(encoding="utf-8") == "profiles: {}\n"

    path.unlink()
    path.mkdir()

    with pytest.raises(ConfigError, match="not a regular file"):
        set_profile(
            ClientProfile(
                name="company", endpoint="https://api.example", token=SecretStr("rotated")
            )
        )


def test_sdk_broken_profile_file_never_reaches_cli_output(
    monkeypatch: pytest.MonkeyPatch,
    tmp_path: Path,
    capsys: pytest.CaptureFixture[str],
) -> None:
    state = tmp_path / "state"
    state.mkdir(mode=CONFIG_DIRECTORY_MODE)
    stored = "unbalanced-quote-profile-value"
    # An unterminated quote: PyYAML reports the offending source line verbatim,
    # which is the line holding the credential.
    (state / "config.yaml").write_text(
        f'active_profile: default\nprofiles:\n  default:\n    token: "{stored}\n',
        encoding="utf-8",
    )
    monkeypatch.setenv("LAZYCLOUD_HOME", str(state))

    with pytest.raises(SystemExit) as raised:
        client_start(args=["profile", "list"], prog_name="lazycloud")

    assert raised.value.code == 1
    captured = capsys.readouterr()
    assert stored not in captured.out
    assert stored not in captured.err


def test_cli_token_set_saves_token_that_token_show_reports() -> None:
    assert invoke_cli("token", "set", "cli-token").exit_code == 0

    shown = invoke_cli("--json", "token", "show")

    assert shown.exit_code == 0, shown.output
    assert json.loads(shown.output)["token"] == "set"
    assert get_profile(apply_env=False).token.get_secret_value() == "cli-token"
