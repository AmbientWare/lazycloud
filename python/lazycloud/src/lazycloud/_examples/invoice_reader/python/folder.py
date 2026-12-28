"""Read every PDF in a folder on this computer, one remote call per file.

Run with `uv run python folder.py <folder>`.
"""

import sys
from pathlib import Path

from lazycloud.exceptions import RemoteTaskError

from app import MAX_FOLDER_FILES, PDFS, read_invoice
from invoice_reader.models import MAX_PDF_BYTES, InvoiceRow, Rejection, pdf_name


def upload(path: Path) -> tuple[str, str]:
    """Store the PDF in the volume and return the arguments of its call."""
    pdf = path.read_bytes()
    name = pdf_name(pdf)
    PDFS.write_bytes(name, pdf)
    return path.name, name


def describe(name: str, result: InvoiceRow | Rejection | Exception) -> str:
    match result:
        case RemoteTaskError() as error:
            return f"{name}: {error}; run the folder again to retry it"
        case Exception() as error:
            return f"{name}: {error}"
        case Rejection(reason=reason):
            return f"{name}: rejected, {reason}"
        case InvoiceRow() as row:
            review = f", needs review: {row.review_reason}" if row.needs_review else ""
            total = f"{row.total_minor} {row.currency} in minor units"
            return f"{name}: {row.vendor} {row.invoice_number}, {total}{review}"


def main() -> None:
    if len(sys.argv) != 2:
        raise SystemExit("usage: python folder.py <folder>")
    paths = sorted(Path(sys.argv[1]).glob("*.pdf"))
    if not paths:
        raise SystemExit(f"no .pdf files in {sys.argv[1]}")
    if len(paths) > MAX_FOLDER_FILES:
        raise SystemExit(f"{len(paths)} PDFs; a run takes at most {MAX_FOLDER_FILES}")
    too_big = [path.name for path in paths if path.stat().st_size > MAX_PDF_BYTES]
    if too_big:
        raise SystemExit(f"over {MAX_PDF_BYTES} bytes: {', '.join(too_big)}")
    PDFS.create()
    calls = [upload(path) for path in paths]
    results = list(read_invoice.map(calls, return_exceptions=True))
    for path, result in zip(paths, results, strict=True):
        print(describe(path.name, result))
    failed = sum(isinstance(result, Exception) for result in results)
    if failed:
        raise SystemExit(f"{failed} of {len(paths)} files failed")


if __name__ == "__main__":
    main()
