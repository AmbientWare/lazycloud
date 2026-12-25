"""Turn invoice PDFs into checked rows.

Store the secret with `uv run python -m invoice_reader.configure`, then deploy
with `uv run lazycloud deploy invoice_reader.app:app`.
"""

from lazycloud import App, Autoscaler, Image, Map, Secret, Volume

from invoice_reader.api import create_api
from invoice_reader.models import InvoiceRow, Rejection
from invoice_reader.reader import read_pdf

MAX_FOLDER_FILES = 500

app = App("invoice_reader")

OPENAI_API_KEY = Secret("OPENAI_API_KEY")

ROWS = Map("invoice-reader-rows")
PDFS = Volume("invoice-reader-pdfs", "/pdfs")

image = Image.from_uv(".")
reader_image = Image.from_uv(".", groups=["read"])


@app.function(
    name="read-invoice",
    image=reader_image,
    cpu=1,
    memory="1Gi",
    concurrency=4,
    autoscaler=Autoscaler(max_containers=5, tasks_per_container=4),
    max_pending_tasks=2 * MAX_FOLDER_FILES,
    timeout_seconds=90,
    retries=2,
    retry_delay_seconds=10,
    secrets=[OPENAI_API_KEY.name],
    volumes=[PDFS],
)
def read_invoice(filename: str, pdf_name: str) -> InvoiceRow | Rejection:
    from invoice_reader.extract import extract_invoice
    from invoice_reader.pdf import pdf_text

    pdf = (PDFS.path() / pdf_name).read_bytes()
    return read_pdf(filename, pdf, ROWS, pdf_text=pdf_text, extract=extract_invoice)


api = create_api(ROWS, PDFS.path(), read_invoice.remote)
service = app.asgi(
    name="invoices",
    image=image,
    cpu=0.25,
    memory="512Mi",
    volumes=[PDFS],
    concurrent_requests=8,
    keep_warm_seconds=60,
    # An upload waits for every attempt of its read-invoice call.
    timeout_seconds=360,
)(api)
