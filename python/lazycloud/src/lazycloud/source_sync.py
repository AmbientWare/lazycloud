from __future__ import annotations

import hashlib
import os
import stat
import time
import zipfile
from collections.abc import Callable, Iterable, Iterator, Mapping, Sequence
from contextlib import contextmanager
from dataclasses import dataclass
from pathlib import Path, PurePosixPath
from tempfile import TemporaryDirectory

from pathspec import PathSpec
from pathspec.patterns.gitignore.spec import GitIgnoreSpecPattern

from lazycloud._shared.resources import binary_size

SOURCE_IGNORE_FILE = ".lazycloudignore"
PLATFORM_DIRECTORY = ".lazycloud/"
ZIP_EPOCH = (1980, 1, 1, 0, 0, 0)
ARCHIVE_CHUNK_SIZE = 1024 * 1024
REMOVED_ENTRY = b"LAZYCLOUD.removed"

BASELINE_IGNORE_PATTERNS: tuple[str, ...] = (
    ".git",
    SOURCE_IGNORE_FILE,
    ".venv",
    "venv",
    "**/.venv/",
    "__pycache__",
    "**/__pycache__/",
    "*.pyc",
    ".env",
    ".env.local",
    ".envrc",
    PLATFORM_DIRECTORY,
)

DEFAULT_IGNORE_PATTERNS: tuple[str, ...] = (
    *BASELINE_IGNORE_PATTERNS,
    ".idea",
    ".python-version",
    ".vscode",
    ".DS_Store",
    ".config",
    ".coverage",
    ".pytest_cache",
    ".ruff_cache",
    ".dockerignore",
    ".ipynb_checkpoints",
    "**/.pytest_cache/",
    "**/node_modules/",
    "**/playwright-report/",
    "**/test-results/",
    ".next/",
    ".circleci",
    ".agents/",
    ".claude/",
    "AGENTS.md",
)

SOURCE_IGNORE_FILE_HEADER = (
    "# Written by the LazyCloud SDK. Edit and commit it; patterns use gitignore syntax.",
    "# A short baseline (.git, .venv, __pycache__, .env, .lazycloud/) always applies.",
)
SOURCE_IGNORE_FILE_WRITTEN_NOTICE = (
    f"Wrote {SOURCE_IGNORE_FILE} with the default ignore patterns. Edit and commit it."
)


class SourceSyncError(RuntimeError):
    pass


@dataclass(frozen=True, slots=True)
class SourceArchive:
    path: Path
    sha256: str
    size: int
    files: tuple[str, ...]


def source_files(
    root: Path,
    *,
    archive_prefix: Sequence[str] = (),
    progress: Callable[[str], None] | None = None,
) -> dict[str, Path]:
    prefix = _validate_archive_prefix(archive_prefix)
    reporter = _ArchiveProgress(progress)
    reporter.update("collecting files", force=True)
    return {
        PurePosixPath(*prefix, _relative_posix(root, path)).as_posix(): path
        for path in _walk_source_files(root, progress=reporter)
    }


@contextmanager
def source_archive(
    files: Mapping[str, Path],
    *,
    removed: Iterable[str] = (),
    progress: Callable[[str], None] | None = None,
) -> Iterator[SourceArchive]:
    reporter = _ArchiveProgress(progress)
    with TemporaryDirectory(prefix="lazycloud-source-") as temporary:
        path = Path(temporary) / "source.zip"
        _zip_files(files, removed, path=path, progress=reporter)
        size = path.stat().st_size
        digest = hashlib.sha256()
        reporter.update(f"hashing   0% · {binary_size(size)}", force=True)
        completed = 0
        with path.open("rb") as source:
            while chunk := source.read(ARCHIVE_CHUNK_SIZE):
                digest.update(chunk)
                completed += len(chunk)
                reporter.update(f"hashing {completed * 100 // size:3}% · {binary_size(size)}")
        reporter.update(f"hashing 100% · {binary_size(size)}", force=True)
        yield SourceArchive(path=path, sha256=digest.hexdigest(), size=size, files=tuple(files))


@dataclass(slots=True)
class _ArchiveProgress:
    callback: Callable[[str], None] | None
    last_update: float = 0

    def update(self, summary: str, *, force: bool = False) -> None:
        if self.callback is None:
            return
        now = time.monotonic()
        if force or now - self.last_update >= 0.25:
            self.callback(summary)
            self.last_update = now

    def collection(self, files: int, folders: int) -> None:
        file_label = "file" if files == 1 else "files"
        folder_label = "folder" if folders == 1 else "folders"
        self.update(f"collecting · {files:,} {file_label}, {folders:,} {folder_label}")

    def compression(
        self,
        completed_files: int,
        total_files: int,
        completed_bytes: int,
        total_bytes: int,
        *,
        force: bool = False,
    ) -> None:
        percent = (
            min(100, completed_bytes * 100 // total_bytes)
            if total_bytes
            else (100 if completed_files == total_files else 0)
        )
        file_label = "file" if total_files == 1 else "files"
        self.update(
            f"compressing {percent:3}% · {completed_files:,}/{total_files:,} {file_label} · "
            f"{binary_size(completed_bytes)}/{binary_size(total_bytes)}",
            force=force,
        )


def collect_source_files(root: Path) -> tuple[Path, ...]:
    return tuple(_walk_source_files(root.expanduser().resolve()))


def ensure_source_ignore_file(root: Path) -> bool:
    ignore_file = root / SOURCE_IGNORE_FILE
    if ignore_file.exists():
        return False
    ignore_file.write_text(
        "\n".join((*SOURCE_IGNORE_FILE_HEADER, *DEFAULT_IGNORE_PATTERNS)) + "\n",
        encoding="utf-8",
    )
    return True


def _ignore_patterns(root: Path) -> tuple[str, ...]:
    ignore_file = root / SOURCE_IGNORE_FILE
    if not ignore_file.is_file():
        return DEFAULT_IGNORE_PATTERNS
    lines = tuple(
        line
        for line in (raw.strip() for raw in ignore_file.read_text(encoding="utf-8").splitlines())
        if line and not line.startswith("#")
    )
    # The last match wins, so a user's pattern cannot bring the platform's
    # own directory back.
    return (*BASELINE_IGNORE_PATTERNS, *lines, PLATFORM_DIRECTORY)


def _walk_source_files(root: Path, *, progress: _ArchiveProgress | None = None) -> Iterable[Path]:
    file_count = 0
    directory_count = 0
    ignored = PathSpec.from_lines(GitIgnoreSpecPattern, _ignore_patterns(root))
    outputs = _own_output_files()
    for current_root, dirs, files in os.walk(root):
        directory_count += 1
        if progress is not None:
            progress.collection(file_count, directory_count)
        current = Path(current_root)
        dirs[:] = [
            dirname
            for dirname in sorted(dirs)
            if not _matches(ignored, _relative_posix(root, current / dirname), directory=True)
        ]
        for filename in sorted(files):
            path = current / filename
            relative = _relative_posix(root, path)
            if _matches(ignored, relative, directory=False):
                continue
            if outputs and _file_identity(path) in outputs:
                continue
            file_count += 1
            if progress is not None:
                progress.collection(file_count, directory_count)
            yield path


def _own_output_files() -> frozenset[tuple[int, int]]:
    files: set[tuple[int, int]] = set()
    for descriptor in (1, 2):
        try:
            status = os.fstat(descriptor)
        except OSError:
            continue
        if stat.S_ISREG(status.st_mode):
            files.add((status.st_dev, status.st_ino))
    return frozenset(files)


def _file_identity(path: Path) -> tuple[int, int] | None:
    try:
        status = path.stat()
    except OSError:
        return None
    return status.st_dev, status.st_ino


def _zip_files(
    files: Mapping[str, Path],
    removed: Iterable[str],
    *,
    path: Path,
    progress: _ArchiveProgress,
) -> None:
    total_bytes = sum(file.stat().st_size for file in files.values())
    completed_bytes = 0
    progress.compression(0, len(files), 0, total_bytes, force=True)
    with zipfile.ZipFile(path, "w", compression=zipfile.ZIP_DEFLATED) as archive:
        for name in removed:
            gone = zipfile.ZipInfo(name, ZIP_EPOCH)
            gone.comment = REMOVED_ENTRY
            archive.writestr(gone, b"")
        for index, (name, file) in enumerate(files.items()):
            status = file.stat()
            info = zipfile.ZipInfo(name, ZIP_EPOCH)
            info.compress_type = zipfile.ZIP_DEFLATED
            info.external_attr = stat.S_IMODE(status.st_mode) << 16
            info.file_size = status.st_size
            with file.open("rb") as source, archive.open(info, "w") as target:
                while chunk := source.read(ARCHIVE_CHUNK_SIZE):
                    target.write(chunk)
                    completed_bytes += len(chunk)
                    progress.compression(index, len(files), completed_bytes, total_bytes)
            progress.compression(index + 1, len(files), completed_bytes, total_bytes)
    progress.compression(len(files), len(files), completed_bytes, total_bytes, force=True)
    progress.update("finalizing archive", force=True)


def _validate_archive_prefix(parts: Sequence[str]) -> tuple[str, ...]:
    selected = tuple(parts)
    if any(not part or not part.isidentifier() for part in selected):
        raise SourceSyncError("source archive prefix must contain importable module names")
    return selected


def _matches(spec: PathSpec[GitIgnoreSpecPattern], relative_path: str, *, directory: bool) -> bool:
    normalized = _normalize_relative_path(relative_path)
    if not normalized:
        return False
    # A trailing slash is how gitignore syntax tells `build/` (directory only) from a
    # file of the same name, and lets a pruned directory take its contents with it.
    return spec.match_file(f"{normalized}/" if directory else normalized)


def _normalize_relative_path(path: str) -> str:
    value = path.replace("\\", "/")
    while value.startswith("./"):
        value = value[2:]
    return value.strip("/")


def _relative_posix(root: Path, path: Path) -> str:
    return path.relative_to(root).as_posix()


__all__ = [
    "REMOVED_ENTRY",
    "SOURCE_IGNORE_FILE",
    "SOURCE_IGNORE_FILE_WRITTEN_NOTICE",
    "SourceArchive",
    "SourceSyncError",
    "collect_source_files",
    "ensure_source_ignore_file",
    "source_archive",
    "source_files",
]
