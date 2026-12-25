"""Read one PDF into a stored row: text, fields, totals check, save."""

from collections.abc import Callable
from datetime import UTC, datetime

from lazycloud import Map

from invoice_reader.models import (
    MAX_PDF_BYTES,
    Invoice,
    InvoiceRow,
    Rejection,
    UnreadablePdf,
    content_key,
    review_reason,
)

PdfText = Callable[[bytes], str]
Extract = Callable[[str], Invoice | None]


def read_pdf(
    filename: str,
    pdf: bytes,
    rows: Map,
    *,
    pdf_text: PdfText,
    extract: Extract,
) -> InvoiceRow | Rejection:
    """Return the row for this PDF, reading it only when no row exists yet.

    The row's key is the hash of the bytes, so a second upload, a retry and a
    rerun of a folder all find the first row and skip the model call.
    """
    if len(pdf) > MAX_PDF_BYTES:
        return Rejection(filename=filename, reason=f"the file is over {MAX_PDF_BYTES} bytes")
    key = content_key(pdf)
    stored = rows.get(key)
    if stored is not None:
        return InvoiceRow.model_validate(stored)
    try:
        text = pdf_text(pdf)
    except UnreadablePdf as error:
        return Rejection(filename=filename, reason=str(error))
    invoice = extract(text)
    if invoice is None:
        return Rejection(filename=filename, reason="the document is not an invoice")
    row = InvoiceRow(
        id=key,
        filename=filename,
        read_at=datetime.now(UTC),
        review_reason=review_reason(invoice),
        **invoice.model_dump(),
    )
    rows.set(key, row.model_dump(mode="json"), ttl=0)
    return row
