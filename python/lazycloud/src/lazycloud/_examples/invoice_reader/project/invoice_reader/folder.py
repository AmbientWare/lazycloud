"""Read every PDF in a folder on this computer, one remote call per file.

Run with `uv run python -m invoice_reader.folder <folder>`.
"""

import sys
from pathlib import Path

from invoice_reader.app import MAX_FOLDER_FILES, read_invoice
from invoice_reader.models import MAX_PDF_BYTES, InvoiceRow, Rejection

# One submit request carries its files' bytes, and the API refuses a request near 64 MiB.
MAX_BATCH_BYTES = 32 * 1024 * 1024


def batches(paths: list[Path]) -> list[list[Path]]:
    """The paths in order, split so no batch holds more than `MAX_BATCH_BYTES`."""
    grouped: list[list[Path]] = []
    room = 0
    for path in paths:
        size = path.stat().st_size
        if not grouped or size > room:
            grouped.append([])
            room = MAX_BATCH_BYTES
        grouped[-1].append(path)
        room -= size
    return grouped


def describe(name: str, result: InvoiceRow | Rejection | None) -> str:
    match result:
        case None:
            return f"{name}: failed after its retries; run the folder again to retry it"
        case Rejection(reason=reason):
            return f"{name}: rejected, {reason}"
        case InvoiceRow() as row:
            review = f", needs review: {row.review_reason}" if row.needs_review else ""
            total = f"{row.total_minor} {row.currency} in minor units"
            return f"{name}: {row.vendor} {row.invoice_number}, {total}{review}"


def main() -> None:
    if len(sys.argv) != 2:
        raise SystemExit("usage: python -m invoice_reader.folder <folder>")
    paths = sorted(Path(sys.argv[1]).glob("*.pdf"))
    if not paths:
        raise SystemExit(f"no .pdf files in {sys.argv[1]}")
    if len(paths) > MAX_FOLDER_FILES:
        raise SystemExit(f"{len(paths)} PDFs; a run takes at most {MAX_FOLDER_FILES}")
    too_big = [path.name for path in paths if path.stat().st_size > MAX_PDF_BYTES]
    if too_big:
        raise SystemExit(f"over {MAX_PDF_BYTES} bytes: {', '.join(too_big)}")
    results = [
        result
        for batch in batches(paths)
        for result in read_invoice.map([(path.name, path.read_bytes()) for path in batch])
    ]
    for path, result in zip(paths, results, strict=True):
        print(describe(path.name, result))
    failed = sum(result is None for result in results)
    if failed:
        raise SystemExit(f"{failed} of {len(paths)} files failed")


if __name__ == "__main__":
    main()
