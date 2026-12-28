"""Records shared by the reader, the API and the rows map."""

from __future__ import annotations

import hashlib
from collections.abc import Mapping
from datetime import date, datetime
from typing import Any

from pydantic import BaseModel, Field, computed_field

# Far above any one invoice, and small enough to read into memory.
MAX_PDF_BYTES = 10 * 1024 * 1024


class LineItem(BaseModel):
    description: str
    amount_minor: int = Field(
        description="Line total in the currency's smallest unit; negative for a discount."
    )


class Invoice(BaseModel):
    vendor: str = Field(description="Who issued the invoice.")
    invoice_number: str
    invoice_date: date | None = Field(description="null when the invoice prints no date.")
    due_date: date | None = Field(description="null when the invoice prints no due date.")
    currency: str = Field(pattern=r"^[A-Z]{3}$", description="ISO 4217 code, such as USD.")
    total_minor: int = Field(
        description="Amount due in the currency's smallest unit: 1,234.50 USD is 123450."
    )
    line_items: list[LineItem]


class Extraction(BaseModel):
    """What the model returns for one document."""

    invoice: Invoice | None = Field(description="null when the document is not an invoice.")


class InvoiceRow(Invoice):
    """One stored invoice. `id` is the SHA-256 of the PDF, so a PDF has one row."""

    id: str
    filename: str
    read_at: datetime
    review_reason: str | None = None

    @computed_field
    @property
    def needs_review(self) -> bool:
        return self.review_reason is not None


class Rejection(BaseModel):
    """A file the reader refused, with the reason. Nothing is stored for it."""

    filename: str
    reason: str


class UnreadablePdf(ValueError):
    """The file is refused for a reason a retry cannot fix."""


def content_key(pdf: bytes) -> str:
    return hashlib.sha256(pdf).hexdigest()


def pdf_name(pdf: bytes) -> str:
    """The PDF's file name in the volume, the same every time for the same file."""
    return f"{content_key(pdf)}.pdf"


def review_reason(invoice: Invoice) -> str | None:
    """Why a person should look at this invoice, or None when the lines match the total."""
    if not invoice.line_items:
        return "no line items found"
    lines = sum(item.amount_minor for item in invoice.line_items)
    if lines != invoice.total_minor:
        return f"line items add up to {lines}, the total says {invoice.total_minor}"
    return None


def load_rows(rows: Mapping[str, Any]) -> list[InvoiceRow]:
    """Every stored row, oldest first. A row deleted while listing is skipped."""
    found = (rows.get(key) for key in rows)
    return sorted(
        (InvoiceRow.model_validate(value) for value in found if value is not None),
        key=lambda row: row.read_at,
    )
