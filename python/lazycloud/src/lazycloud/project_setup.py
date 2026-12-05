from __future__ import annotations

import os
import shutil
from dataclasses import dataclass
from pathlib import Path

from lazycloud.example_catalog import bundled_files

_RULES_START = "<!-- lazycloud stack: start -->"
_RULES_END = "<!-- lazycloud stack: end -->"
_MANAGED = b"managed-by: lazycloud stack"
_SKILLS = Path(".agents") / "skills"
_CLAUDE_SKILLS = Path(".claude") / "skills"


@dataclass(frozen=True)
class ProjectSetup:
    rules: Path
    skills: tuple[str, ...]


@dataclass(frozen=True)
class _Plan:
    rules_path: Path
    rules: str
    skills: dict[Path, dict[str, bytes]]
    links: dict[Path, Path]


def set_up_project(root: Path, *, force: bool = False) -> ProjectSetup:
    plan = _plan(root.expanduser().resolve(), force)
    for directory, content in plan.skills.items():
        if directory.is_symlink() or directory.is_file():
            directory.unlink()
        elif directory.exists():
            shutil.rmtree(directory)
        for relative, data in content.items():
            destination = directory / relative
            destination.parent.mkdir(parents=True, exist_ok=True)
            destination.write_bytes(data)
    for link, target in plan.links.items():
        link.parent.mkdir(parents=True, exist_ok=True)
        link.symlink_to(target, target_is_directory=True)
    plan.rules_path.write_bytes(plan.rules.encode("utf-8"))
    return ProjectSetup(
        rules=plan.rules_path, skills=tuple(directory.name for directory in plan.skills)
    )


def project_is_set_up(root: Path) -> bool:
    existing = _read_rules(root.expanduser().resolve() / "AGENTS.md")
    return existing is not None and _marker_span(existing)[0] is not None


def _plan(root: Path, force: bool) -> _Plan:
    if not root.is_dir():
        raise ValueError(f"not a directory: {root}")
    bundle = bundled_files("_guidance")
    skills_root = root / _SKILLS
    skills: dict[Path, dict[str, bytes]] = {}
    for path, content in bundle.items():
        if path.startswith("skills/"):
            name, _, relative = path.removeprefix("skills/").partition("/")
            skills.setdefault(skills_root / name, {})[relative] = content

    rules_path = root / "AGENTS.md"
    if rules_path.is_symlink():
        raise ValueError(f"refusing to write through symlink: {rules_path}")
    for path in (root / ".agents", skills_root, root / _CLAUDE_SKILLS.parent):
        if path.is_symlink():
            raise ValueError(f"refusing to write through symlink: {path}")
        if path.exists() and not path.is_dir():
            raise ValueError(f"not a directory: {path}")
    rules = _merged_rules(rules_path, bundle["stack/AGENTS.md"].decode("utf-8"))
    foreign = [str(path) for path in skills if not force and not _replaceable(path)]
    if foreign:
        raise ValueError(
            "these paths hold skills lazycloud stack did not install: "
            + ", ".join(foreign)
            + "; rename them, or pass --force to replace them"
        )
    links, blocked = _claude_links(root, tuple(skills))
    if blocked:
        raise ValueError(
            "these paths are where Claude Code reads the skills: "
            + ", ".join(blocked)
            + "; remove or rename them"
        )
    return _Plan(rules_path=rules_path, rules=rules, skills=skills, links=links)


def _replaceable(directory: Path) -> bool:
    if directory.is_symlink():
        return False
    if not directory.exists():
        return True
    manifest = directory / "SKILL.md"
    return manifest.is_file() and _MANAGED in manifest.read_bytes()


def _read_rules(path: Path) -> str | None:
    if not path.exists():
        return None
    if not path.is_file():
        raise ValueError(f"not a file: {path}")
    try:
        return path.read_bytes().decode("utf-8")
    except UnicodeDecodeError as exc:
        raise ValueError(f"{path} is not UTF-8 text") from exc


def _marker_span(text: str) -> tuple[int | None, int | None]:
    start = end = None
    offset = 0
    for line in text.splitlines(keepends=True):
        marker = line.strip()
        if marker == _RULES_START and start is None:
            start = offset
        elif marker == _RULES_END and end is None:
            end = offset + len(line.rstrip("\r\n"))
        offset += len(line)
    return start, end


def _merged_rules(path: Path, bundled: str) -> str:
    section = f"{_RULES_START}\n{bundled.strip()}\n{_RULES_END}"
    existing = _read_rules(path)
    if existing is None or not existing.strip():
        return section + "\n"
    if "\r\n" in existing:
        section = section.replace("\n", "\r\n")
    newline = "\r\n" if "\r\n" in existing else "\n"
    start, end = _marker_span(existing)
    if start is None and end is None:
        return f"{existing.rstrip()}{newline}{newline}{section}{newline}"
    if start is None or end is None or end < start:
        raise ValueError(f"{path} has an unmatched lazycloud stack marker; remove it and rerun")
    return existing[:start] + section + existing[end:]


def _claude_links(root: Path, skills: tuple[Path, ...]) -> tuple[dict[Path, Path], list[str]]:
    claude_skills = root / _CLAUDE_SKILLS
    shared = Path(os.path.relpath(root / _SKILLS, claude_skills.parent))
    if claude_skills.is_symlink():
        return {}, [] if claude_skills.resolve() == root / _SKILLS else [str(claude_skills)]
    if not claude_skills.exists():
        return {claude_skills: shared}, []
    if not claude_skills.is_dir():
        return {}, [str(claude_skills)]
    links: dict[Path, Path] = {}
    blocked: list[str] = []
    for skill in skills:
        link = claude_skills / skill.name
        if link.is_symlink() and link.resolve() == skill:
            continue
        if link.is_symlink() or link.exists():
            blocked.append(str(link))
        else:
            links[link] = Path("..") / shared / skill.name
    return links, blocked
