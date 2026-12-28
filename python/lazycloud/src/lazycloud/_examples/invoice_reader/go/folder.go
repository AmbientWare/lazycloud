package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	lazycloud "github.com/AmbientWare/lazycloud-go"

	"invoice-reader/internal/invoice"
)

// readFolder reads every PDF in a folder on this computer, with one remote call
// per file.
func readFolder(ctx context.Context, folder string) error {
	paths, err := filepath.Glob(filepath.Join(folder, "*.pdf"))
	if err != nil {
		return err
	}
	if len(paths) == 0 {
		return fmt.Errorf("no .pdf files in %s", folder)
	}
	if len(paths) > maxFolderFiles {
		return fmt.Errorf("%d PDFs; a run takes at most %d", len(paths), maxFolderFiles)
	}
	var tooBig []string
	for _, path := range paths {
		file, err := os.Stat(path)
		if err != nil {
			return err
		}
		if file.Size() > invoice.MaxPDFBytes {
			tooBig = append(tooBig, filepath.Base(path))
		}
	}
	if len(tooBig) > 0 {
		return fmt.Errorf("over %d bytes: %s", invoice.MaxPDFBytes, strings.Join(tooBig, ", "))
	}
	if _, err := pdfs.Create(ctx); err != nil {
		return err
	}
	inputs := make([]readInput, len(paths))
	for i, path := range paths {
		if inputs[i], err = upload(ctx, path); err != nil {
			return err
		}
	}
	read, failed := 0, 0
	for reading, err := range readInvoice.Map(ctx, inputs) {
		if _, callFailed := errors.AsType[*lazycloud.RemoteTaskError](err); err != nil && !callFailed {
			return err
		}
		if err != nil {
			failed++
		}
		fmt.Printf("%s: %s\n", inputs[read].Filename, describe(reading, err))
		read++
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d files failed", failed, len(paths))
	}
	return nil
}

func upload(ctx context.Context, path string) (readInput, error) {
	pdf, err := os.ReadFile(path)
	if err != nil {
		return readInput{}, err
	}
	input := readInput{Filename: filepath.Base(path), PDFName: invoice.FileName(pdf)}
	return input, pdfs.Files().Write(ctx, input.PDFName, pdf)
}

func describe(reading invoice.Reading, err error) string {
	switch {
	case err != nil:
		return fmt.Sprintf("failed after its retries: %v; run the folder again to retry it", err)
	case reading.Row == nil:
		return "rejected, " + reading.Rejected
	}
	row := reading.Row
	line := fmt.Sprintf("%s %s, %d %s in minor units", row.Vendor, row.InvoiceNumber, row.TotalMinor, row.Currency)
	if row.NeedsReview {
		line += ", needs review: " + *row.ReviewReason
	}
	return line
}
