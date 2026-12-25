"""HTTP routes that upload one invoice, list the rows and download them as CSV."""

from collections.abc import Callable
from pathlib import Path
from typing import Annotated

from fastapi import Depends, FastAPI, HTTPException, Query, Request, Response
from lazycloud import Map

from invoice_reader.export import rows_csv
from invoice_reader.models import (
    MAX_PDF_BYTES,
    InvoiceRow,
    Rejection,
    content_key,
    load_rows,
    pdf_name,
)

ReadInvoice = Callable[[str, str], InvoiceRow | Rejection]
Filename = Annotated[str, Query(min_length=1, max_length=200)]


async def pdf_body(request: Request) -> bytes:
    body = bytearray()
    async for chunk in request.stream():
        body += chunk
        if len(body) > MAX_PDF_BYTES:
            raise HTTPException(413, f"a PDF may be at most {MAX_PDF_BYTES} bytes")
    if not body:
        raise HTTPException(400, "send the PDF as the request body")
    return bytes(body)


def create_api(rows: Map, pdfs: Path, read_invoice: ReadInvoice) -> FastAPI:
    api = FastAPI(title="Invoice reader")

    @api.post("/invoices")
    def upload_invoice(
        pdf: Annotated[bytes, Depends(pdf_body)], filename: Filename = "invoice.pdf"
    ) -> InvoiceRow:
        stored = rows.get(content_key(pdf))
        if stored is not None:
            return InvoiceRow.model_validate(stored)
        name = pdf_name(pdf)
        (pdfs / name).write_bytes(pdf)
        try:
            result = read_invoice(filename, name)
        except Exception as error:
            # The call raises the SDK's error or the reader's own, and either can quote a traceback.
            print(f"reading {filename!r} failed: {error}", flush=True)
            raise HTTPException(502, "the invoice could not be read; try again") from None
        if isinstance(result, Rejection):
            raise HTTPException(422, result.reason)
        return result

    @api.get("/invoices")
    def list_invoices() -> list[InvoiceRow]:
        return load_rows(rows)

    @api.get("/invoices.csv")
    def download_csv() -> Response:
        return Response(
            rows_csv(load_rows(rows)),
            media_type="text/csv",
            headers={"Content-Disposition": 'attachment; filename="invoices.csv"'},
        )

    return api
