// Package web has the HTTP routes that upload one invoice, list the rows and
// download them as CSV.
package web

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"

	"invoice-reader/internal/invoice"
)

const maxFilenameBytes = 200

type server struct {
	rows invoice.Rows
	pdfs string
	read func(ctx context.Context, filename, pdfName string) (invoice.Reading, error)
}

// New builds the API. It puts each upload in the directory pdfs, where read
// finds it by name.
func New(rows invoice.Rows, pdfs string, read func(ctx context.Context, filename, pdfName string) (invoice.Reading, error)) http.Handler {
	s := server{rows: rows, pdfs: pdfs, read: read}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /invoices", s.upload)
	mux.HandleFunc("GET /invoices", s.list)
	mux.HandleFunc("GET /invoices.csv", s.downloadCSV)
	return mux
}

func (s server) upload(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	filename := cmp.Or(r.URL.Query().Get("filename"), "invoice.pdf")
	if len(filename) > maxFilenameBytes {
		refuse(w, http.StatusUnprocessableEntity, fmt.Sprintf("a filename may be at most %d bytes", maxFilenameBytes))
		return
	}
	pdf, err := io.ReadAll(http.MaxBytesReader(w, r.Body, invoice.MaxPDFBytes))
	if _, tooBig := errors.AsType[*http.MaxBytesError](err); tooBig {
		refuse(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("a PDF may be at most %d bytes", invoice.MaxPDFBytes))
		return
	}
	if err != nil || len(pdf) == 0 {
		refuse(w, http.StatusBadRequest, "send the PDF as the request body")
		return
	}
	stored, ok, err := s.rows.Get(ctx, invoice.ID(pdf))
	if err != nil {
		fail(ctx, w, err)
		return
	}
	if ok {
		writeJSON(w, http.StatusOK, stored)
		return
	}
	name := invoice.FileName(pdf)
	if err := os.WriteFile(filepath.Join(s.pdfs, name), pdf, 0o644); err != nil {
		fail(ctx, w, err)
		return
	}
	reading, err := s.read(ctx, filename, name)
	if err != nil {
		slog.ErrorContext(ctx, "read an invoice", "filename", filename, "error", err)
		refuse(w, http.StatusBadGateway, "the invoice could not be read; try again")
		return
	}
	if reading.Row == nil {
		refuse(w, http.StatusUnprocessableEntity, reading.Rejected)
		return
	}
	writeJSON(w, http.StatusOK, reading.Row)
}

func (s server) list(w http.ResponseWriter, r *http.Request) {
	rows, err := invoice.List(r.Context(), s.rows)
	if err != nil {
		fail(r.Context(), w, err)
		return
	}
	writeJSON(w, http.StatusOK, rows)
}

func (s server) downloadCSV(w http.ResponseWriter, r *http.Request) {
	rows, err := invoice.List(r.Context(), s.rows)
	if err != nil {
		fail(r.Context(), w, err)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="invoices.csv"`)
	_ = invoice.WriteCSV(w, rows) // It fails only when the caller left.
}

func fail(ctx context.Context, w http.ResponseWriter, err error) {
	slog.ErrorContext(ctx, "request failed", "error", err)
	refuse(w, http.StatusInternalServerError, "something went wrong; try again")
}

func refuse(w http.ResponseWriter, status int, detail string) {
	writeJSON(w, status, map[string]string{"detail": detail})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.MarshalWrite(w, value) // It fails only when the caller left.
}
