// Invoice-reader turns invoice PDFs into checked rows.
//
// Store the OpenAI API key with `go run . configure`, then deploy with
// `lazycloud deploy`.
package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	lazycloud "github.com/AmbientWare/lazycloud-go"

	"invoice-reader/internal/invoice"
	"invoice-reader/internal/web"
)

const maxFolderFiles = 500

var app = lazycloud.NewApp("invoice_reader")

var openAIKey = lazycloud.Secret{Name: "OPENAI_API_KEY"}

var (
	rows = invoice.Rows{Name: "invoice-reader-rows"}
	pdfs = lazycloud.Volume{Name: "invoice-reader-pdfs", MountPath: "/pdfs"}
)

var readerImage = &lazycloud.Image{Commands: []string{
	"apt-get update && apt-get install -y --no-install-recommends poppler-utils && rm -rf /var/lib/apt/lists/*",
}}

type readInput struct {
	Filename string `json:"filename"`
	PDFName  string `json:"pdf_name"`
}

var readInvoice = app.Function("read-invoice", func(ctx context.Context, in readInput) (invoice.Reading, error) {
	pdf, err := os.ReadFile(filepath.Join(pdfs.Path(), in.PDFName))
	if err != nil {
		return invoice.Reading{}, err
	}
	return invoice.Read(ctx, rows, os.Getenv(openAIKey.Name), in.Filename, pdf)
}, lazycloud.FunctionOptions{
	Image:           readerImage,
	CPU:             1,
	Memory:          "1Gi",
	Concurrency:     4,
	Autoscaler:      &lazycloud.Autoscaler{MaxContainers: new(5), TasksPerContainer: 4},
	MaxPendingTasks: 2 * maxFolderFiles,
	Timeout:         90 * time.Second,
	Retries:         new(2),
	RetryDelay:      10 * time.Second,
	Secrets:         []string{openAIKey.Name},
	Volumes:         []lazycloud.VolumeMount{pdfs},
})

var _ = app.Web("invoices", web.New(rows, pdfs.Path(), readRemotely), lazycloud.WebOptions{
	CPU:         0.25,
	Memory:      "512Mi",
	Volumes:     []lazycloud.VolumeMount{pdfs},
	Concurrency: 8,
	KeepWarm:    new(time.Minute),
	// An upload waits for every attempt of its read-invoice call.
	Timeout: 6 * time.Minute,
})

func readRemotely(ctx context.Context, filename, pdfName string) (invoice.Reading, error) {
	return readInvoice.Remote(ctx, readInput{Filename: filename, PDFName: pdfName})
}

func main() {
	lazycloud.Main(run, app)
}

func run(ctx context.Context) error {
	switch command := os.Args[1:]; {
	case len(command) == 1 && command[0] == "configure":
		return configure(ctx)
	case len(command) == 2 && command[0] == "folder":
		return readFolder(ctx, command[1])
	case len(command) == 1 && command[0] == "delete-rows":
		return rows.Delete(ctx)
	}
	return errors.New("usage: go run . configure | folder <folder> | delete-rows")
}
