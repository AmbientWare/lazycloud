"""Pull the text layer out of a PDF, or say why the file cannot be read."""

from io import BytesIO

from pypdf import PdfReader
from pypdf.errors import DependencyError, PyPdfError

from invoice_reader.models import UnreadablePdf

MAX_PAGES = 20
MAX_TEXT_CHARS = 60_000


def pdf_text(pdf: bytes) -> str:
    try:
        reader = PdfReader(BytesIO(pdf))
        # An encrypted PDF can still open without a password; only one that needs it is refused.
        if reader.is_encrypted and not reader.decrypt(""):
            raise UnreadablePdf("the PDF is password-protected")
        if len(reader.pages) > MAX_PAGES:
            raise UnreadablePdf(f"the PDF has more than {MAX_PAGES} pages")
        pages = [page.extract_text() for page in reader.pages]
    except (PyPdfError, DependencyError) as error:
        raise UnreadablePdf("the file is not a readable PDF") from error
    text = "\n\n".join(page.strip() for page in pages if page.strip())
    if not text:
        raise UnreadablePdf(
            "the PDF has no text layer; scanned or photographed invoices are not read"
        )
    if len(text) > MAX_TEXT_CHARS:
        raise UnreadablePdf(f"the PDF has more than {MAX_TEXT_CHARS} characters of text")
    return text
