# Invoice reader

An HTTP API takes an invoice PDF, a function reads its text and asks an OpenAI
model for the vendor, number, dates, currency, total and line items, and the
result is stored as one row. A row with no line items, or whose line items
do not add up to its total, is flagged for review. The API lists the rows and downloads them as CSV,
and a second command reads a whole folder of PDFs in parallel.

Run these commands from this downloaded project directory:

```bash
uv sync
uv run lazycloud stack init
uv run lazycloud login
uv run python -m invoice_reader.configure
uv run lazycloud deploy invoice_reader.app:app
```

`configure` asks for an OpenAI API key and stores it as a workspace secret.
Deploy prints the `invoices` API URL. Upload a PDF with a workspace access
token:

```bash
curl --fail-with-body "<invoices-url>/invoices?filename=acme-march.pdf" \
  -H "Authorization: Bearer $LAZYCLOUD_TOKEN" \
  -H "Content-Type: application/pdf" \
  --data-binary @acme-march.pdf
```

The response is the stored row. Uploading the same PDF again returns the same
row. A scanned PDF with no text in it is rejected with a reason, as is a
password-protected file or a document that is not an invoice.

Read every PDF in a folder on your computer, one cloud call per file:

```bash
uv run python -m invoice_reader.folder ./invoices
```

Download all rows as a spreadsheet file:

```bash
curl --fail-with-body "<invoices-url>/invoices.csv" \
  -H "Authorization: Bearer $LAZYCLOUD_TOKEN" -o invoices.csv
```

Money is stored in the currency's smallest unit, so 1,234.50 USD is `123450`.

Delete the app, the `invoice-reader-rows` map, the `invoice-reader-pdfs` volume
and the secret when you no
longer need them.

[Full guide](https://docs.lazycloud.dev/examples/invoice-reader)

## Keep your project reproducible

`stack init` writes agent skills to `.agents/skills` and a rules section to
`AGENTS.md`. Commit them with your code.

`pyproject.toml` pins the SDK version that supplied this example. `uv sync`
creates the local environment and `uv.lock`. Commit the lockfile with your
code; use `uv sync --locked` in CI. Both remote images install from the same
lockfile, and the reader image adds the `read` group.
