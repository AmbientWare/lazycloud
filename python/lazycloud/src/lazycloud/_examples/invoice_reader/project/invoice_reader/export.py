"""Write the rows as CSV that is safe to open in a spreadsheet."""

import csv
from io import StringIO

from invoice_reader.models import InvoiceRow

COLUMNS = (
    "id",
    "filename",
    "vendor",
    "invoice_number",
    "invoice_date",
    "due_date",
    "currency",
    "total_minor",
    "line_items",
    "needs_review",
    "review_reason",
    "read_at",
)


def safe_cell(value: str) -> str:
    """Keep a spreadsheet from running text from an invoice as a formula.

    Excel, Google Sheets and LibreOffice treat a cell that starts with one of
    these characters as a formula; a leading apostrophe makes it plain text.
    """
    if value.lstrip().startswith(("=", "+", "-", "@")) or value.startswith(("\t", "\r")):
        return "'" + value
    return value


def rows_csv(rows: list[InvoiceRow]) -> str:
    out = StringIO()
    writer = csv.writer(out)
    writer.writerow(COLUMNS)
    for row in rows:
        writer.writerow(
            [
                row.id,
                safe_cell(row.filename),
                safe_cell(row.vendor),
                safe_cell(row.invoice_number),
                row.invoice_date.isoformat() if row.invoice_date else "",
                row.due_date.isoformat() if row.due_date else "",
                row.currency,
                row.total_minor,
                len(row.line_items),
                "yes" if row.needs_review else "no",
                row.review_reason or "",
                row.read_at.isoformat(),
            ]
        )
    return out.getvalue()
