from __future__ import annotations

import re
import shlex
from collections.abc import Iterator
from itertools import chain
from pathlib import Path

from lazycloud.cli.main import build_public_cli
from typer._click import Command
from typer.core import TyperArgument, TyperGroup, TyperOption
from typer.main import get_command

ROOT = Path(__file__).parents[3]
PYTHON = "python/lazycloud/src/lazycloud"
DOCUMENTS = ("*.md", "*.mdx")
SCRIPTS = ("*.sh", "*.yml", "*.yaml", "*.tf", "*.tpl", "*Dockerfile")
WRITTEN_IN = (
    ("docs", DOCUMENTS),
    (PYTHON, (*DOCUMENTS, "*.py", "*.go")),
    ("go", (*DOCUMENTS, "*.go")),
    ("internal", ("*.go",)),
    ("web/src", ("*.ts", "*.tsx")),
    ("deploy", (*DOCUMENTS, *SCRIPTS)),
    (".github", (*DOCUMENTS, *SCRIPTS)),
    (".claude/skills", DOCUMENTS),
)
READMES = ("*.md", "python/*/README.md", "conformance/README.md")

# Prose, code and scripts each have their own places where a command can start.
_COMMAND = r"(?:uv run |uvx )?lazycloud (?!\")(?P<rest>[^\n]*)"
_IN_PROSE = re.compile(rf"(?:^[ \t]*(?:\$ |#+ )?|(?P<quote>`)){_COMMAND}", re.MULTILINE)
_IN_CODE = re.compile(rf"""(?:^[ \t]*(?://|\#)[ \t]+|(?P<quote>[`"'])){_COMMAND}""", re.MULTILINE)
_IN_SCRIPT = re.compile(
    rf"""(?:^[ \t]*(?:-[ ])?(?:run:[ ])?|(?:&&|\|\||;|--|\$\()[ ]*|(?P<quote>[`"'])){_COMMAND}""",
    re.MULTILINE,
)
_CODE_BLOCK = re.compile(r"^[ \t]*```(?:go|python|ts|tsx)\b.*?^[ \t]*```", re.MULTILINE | re.DOTALL)
_NOT_COMMANDS = ("filesystem of container ", "runner:")
_CONTINUED = re.compile(r"\\\n\s*")
_END = re.compile(r"\s#|\s>|&&|\|\s|;|\\[nt`\"']|`")
_PLACEHOLDER = re.compile(r"[{$%<…]|^\.+$|^COMMAND$|^$")
_GLOBAL_FLAGS = {"--json", "--debug", "--version", "--help", "-h"}


def _files() -> Iterator[Path]:
    trees = ((ROOT / tree).rglob(pattern) for tree, patterns in WRITTEN_IN for pattern in patterns)
    readmes = (ROOT.glob(pattern) for pattern in READMES)
    for path in sorted(set(chain(*trees, *readmes))):
        tested = ".test." in path.name or path.name.endswith("_test.go")
        if not tested and ".terraform" not in path.parts:
            yield path


def _commands_in(path: Path, text: str) -> Iterator[re.Match[str]]:
    if any(path.match(pattern) for pattern in SCRIPTS):
        yield from _IN_SCRIPT.finditer(text)
    elif any(path.match(pattern) for pattern in DOCUMENTS):
        blocks = [match.span() for match in _CODE_BLOCK.finditer(text)]
        for pattern, wanted in ((_IN_PROSE, False), (_IN_CODE, True)):
            for match in pattern.finditer(text):
                if any(start < match.start() < end for start, end in blocks) is wanted:
                    yield match
    else:
        yield from _IN_CODE.finditer(text)


def _written_commands(path: Path) -> Iterator[tuple[int, str]]:
    text = path.read_text(encoding="utf-8")
    for match in _commands_in(path, text):
        written = match["rest"]
        if written.startswith(_NOT_COMMANDS):
            continue
        if written.endswith("\\"):
            written = _CONTINUED.sub(" ", text[match.start("rest") :]).split("\n", 1)[0]
        quote = match["quote"]
        if quote:
            written = written.split(quote, 1)[0]
        yield text.count("\n", 0, match.start("rest")) + 1, _END.split(written, maxsplit=1)[0]


def _words(written: str) -> list[str]:
    spelled = re.sub(r"[\[\]]", "", written.replace("[options]", ""))
    try:
        return shlex.split(spelled)
    except ValueError:
        return spelled.split()


def _problem(cli: Command, written: str) -> str | None:
    words = [word for word in _words(written) if word not in _GLOBAL_FLAGS]
    command = cli
    while isinstance(command, TyperGroup):
        if not words or _PLACEHOLDER.search(words[0]):
            return None
        name = words.pop(0).rstrip(".,:")
        if name not in command.commands:
            return f"no command {name!r}"
        command = command.commands[name]
    options = {
        flag: param
        for param in command.params
        if isinstance(param, TyperOption)
        for flag in (*param.opts, *param.secondary_opts)
    }
    arguments = [param for param in command.params if isinstance(param, TyperArgument)]
    given = 0
    while words:
        word = words.pop(0)
        if word == "--":
            break
        if word.startswith("-") and len(word) > 1:
            flag, assigned, _ = word.partition("=")
            option = options.get(flag)
            if option is None:
                return f"no option {flag}"
            if not (option.is_flag or assigned) and words:
                words.pop(0)
        elif not _PLACEHOLDER.search(word):
            given += 1
    if all(argument.nargs == 1 for argument in arguments) and given > len(arguments):
        return f"{given} arguments where it takes {len(arguments)}"
    return None


def test_every_command_we_write_for_users_exists_in_the_cli() -> None:
    cli = get_command(build_public_cli())
    wrong = [
        f"{path.relative_to(ROOT)}:{line}: `lazycloud {written.strip()}`: {problem}"
        for path in _files()
        for line, written in _written_commands(path)
        if (problem := _problem(cli, written)) is not None
    ]

    assert not wrong, "\n" + "\n".join(wrong)
