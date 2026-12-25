package invoice

import (
	"encoding/csv"
	"io"
	"strconv"
	"strings"
	"time"
)

var columns = []string{
	"id", "filename", "vendor", "invoice_number", "invoice_date", "due_date", "currency",
	"total_minor", "line_items", "needs_review", "review_reason", "read_at",
}

// WriteCSV writes the rows as a file that is safe to open in a spreadsheet.
func WriteCSV(w io.Writer, rows []Row) error {
	out := csv.NewWriter(w)
	out.UseCRLF = true
	if err := out.Write(columns); err != nil {
		return err
	}
	for _, row := range rows {
		needsReview := "no"
		if row.NeedsReview {
			needsReview = "yes"
		}
		err := out.Write([]string{
			row.ID,
			safeCell(row.Filename),
			safeCell(row.Vendor),
			safeCell(row.InvoiceNumber),
			orEmpty(row.InvoiceDate),
			orEmpty(row.DueDate),
			row.Currency,
			strconv.FormatInt(row.TotalMinor, 10),
			strconv.Itoa(len(row.LineItems)),
			needsReview,
			orEmpty(row.ReviewReason),
			row.ReadAt.Format(time.RFC3339),
		})
		if err != nil {
			return err
		}
	}
	out.Flush()
	return out.Error()
}

// safeCell keeps a spreadsheet from running text from an invoice as a formula.
//
// Excel, Google Sheets and LibreOffice treat a cell that starts with one of
// these characters as a formula; a leading apostrophe makes it plain text.
func safeCell(text string) string {
	if strings.IndexAny(strings.TrimSpace(text), "=+-@") == 0 || strings.IndexAny(text, "\t\r") == 0 {
		return "'" + text
	}
	return text
}

func orEmpty(text *string) string {
	if text == nil {
		return ""
	}
	return *text
}
