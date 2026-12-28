from __future__ import annotations

import json
import stat
from pathlib import Path

import pytest
from lazycloud.cli.main import start as client_start
from lazycloud.config import (
    CONFIG_DIRECTORY_MODE,
    ClientProfile,
    ConfigError,
    get_profile,
    set_profile,
    settings,
)
from pydantic import SecretStr

from tests.cli import invoke_cli


def test_the_profile_file_stays_owner_only_and_is_never_written_through_a_symlink(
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


def test_the_cli_never_prints_the_stored_token(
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

    monkeypatch.setenv("LAZYCLOUD_HOME", str(tmp_path / "fresh"))
    assert invoke_cli("profile", "set", "--token", "cli-token").exit_code == 0
    shown = invoke_cli("--json", "profile", "show")
    assert shown.exit_code == 0, shown.output
    assert "cli-token" not in shown.output
    assert json.loads(shown.output)["token"] == "set"
    assert get_profile(apply_env=False).token.get_secret_value() == "cli-token"
