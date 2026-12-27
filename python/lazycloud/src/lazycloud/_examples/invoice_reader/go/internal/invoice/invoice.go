// Package invoice reads invoice PDFs into checked rows and writes the rows as
// CSV.
package invoice

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"slices"
	"time"

	lazycloud "github.com/AmbientWare/lazycloud-go"
)

// MaxPDFBytes is far above any one invoice, and small enough to read into
// memory.
const MaxPDFBytes = 10 << 20

type LineItem struct {
	Description string `json:"description"`
	AmountMinor int64  `json:"amount_minor"`
}

// Invoice is what the model reads from one document. Amounts are in the
// currency's smallest unit, and dates are nil when the invoice prints none.
type Invoice struct {
	Vendor        string     `json:"vendor"`
	InvoiceNumber string     `json:"invoice_number"`
	InvoiceDate   *string    `json:"invoice_date" schema:"format=date"`
	DueDate       *string    `json:"due_date" schema:"format=date"`
	Currency      string     `json:"currency"`
	TotalMinor    int64      `json:"total_minor"`
	LineItems     []LineItem `json:"line_items"`
}

// Row is one stored invoice. ID is the SHA-256 of the PDF, so a PDF has one
// row.
type Row struct {
	Invoice

	ID           string    `json:"id"`
	Filename     string    `json:"filename"`
	ReadAt       time.Time `json:"read_at"`
	NeedsReview  bool      `json:"needs_review"`
	ReviewReason *string   `json:"review_reason"`
}

// Rows is the map that holds them, by ID.
type Rows = lazycloud.Map[Row]

// ID is the key of a PDF's row, the same every time for the same bytes.
func ID(pdf []byte) string {
	sum := sha256.Sum256(pdf)
	return hex.EncodeToString(sum[:])
}

// FileName is where the volume keeps a PDF.
func FileName(pdf []byte) string { return ID(pdf) + ".pdf" }

var currencyCode = regexp.MustCompile(`^[A-Z]{3}$`)

// check refuses values that do not have the form the schema asks for.
func (i Invoice) check() error {
	if !currencyCode.MatchString(i.Currency) {
		return fmt.Errorf("%q is not a currency code such as USD", i.Currency)
	}
	for _, date := range []*string{i.InvoiceDate, i.DueDate} {
		if date == nil {
			continue
		}
		if _, err := time.Parse(time.DateOnly, *date); err != nil {
			return fmt.Errorf("%q is not a date such as 2026-03-01", *date)
		}
	}
	return nil
}

// reviewReason says why a person should look at this invoice, or nothing when
// its lines match its total.
func (i Invoice) reviewReason() string {
	if len(i.LineItems) == 0 {
		return "no line items found"
	}
	var lines int64
	for _, item := range i.LineItems {
		lines += item.AmountMinor
	}
	if lines != i.TotalMinor {
		return fmt.Sprintf("line items add up to %d, the total says %d", lines, i.TotalMinor)
	}
	return ""
}

// List returns every stored row, oldest first.
func List(ctx context.Context, rows Rows) ([]Row, error) {
	var found []Row
	for id, err := range rows.Keys(ctx) {
		if err != nil {
			return nil, err
		}
		row, ok, err := rows.Get(ctx, id)
		if err != nil {
			return nil, err
		}
		if ok { // It was not deleted since Keys listed it.
			found = append(found, row)
		}
	}
	slices.SortFunc(found, func(a, b Row) int { return a.ReadAt.Compare(b.ReadAt) })
	return found, nil
}
