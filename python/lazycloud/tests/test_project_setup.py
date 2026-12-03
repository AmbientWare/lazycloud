from __future__ import annotations

from pathlib import Path

import pytest

from tests.cli import invoke_cli

MARKERS = "Never edit between `<!-- lazycloud stack: start -->` and its end."


def test_stack_installs_and_updates_skills_and_keeps_the_rules_the_user_wrote(
    tmp_path: Path,
) -> None:
    rules = tmp_path / "AGENTS.md"
    ours = f"# Ours\r\n\r\n{MARKERS}\r\n"
    rules.write_bytes(ours.encode())

    first = invoke_cli("stack", "init", str(tmp_path))
    assert first.exit_code == 0, first.output
    installed = rules.read_bytes().decode()
    assert installed.startswith(ours)
    assert "`lazycloud` before writing" in installed
    for reader in (".agents", ".claude"):
        skill = tmp_path / reader / "skills" / "lazycloud"
        assert (skill / "SKILL.md").is_file()
        assert (skill / "references" / "storage.md").is_file()

    rules.write_bytes((installed + "And never on Mondays.\r\n").encode())
    second = invoke_cli("stack", "update", str(tmp_path))
    assert second.exit_code == 0, second.output
    assert rules.read_bytes().decode() == installed + "And never on Mondays.\r\n"


@pytest.mark.parametrize(
    "in_the_way",
    [".agents/skills/review/SKILL.md", ".claude/skills/review/SKILL.md", ".claude"],
)
def test_stack_writes_nothing_when_something_it_did_not_install_is_in_the_way(
    tmp_path: Path, in_the_way: str
) -> None:
    own = tmp_path / in_the_way
    own.parent.mkdir(parents=True, exist_ok=True)
    own.write_text("Our review.\n", encoding="utf-8")
    before = sorted(path for path in tmp_path.rglob("*"))

    result = invoke_cli("stack", "init", str(tmp_path))

    assert result.exit_code != 0
    assert own.read_text(encoding="utf-8") == "Our review.\n"
    assert sorted(path for path in tmp_path.rglob("*")) == before
